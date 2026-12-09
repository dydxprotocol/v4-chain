package recoverylock

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"cosmossdk.io/core/address"
	errorsmod "cosmossdk.io/errors"
	storetypes "cosmossdk.io/store/types"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/x/authz"

	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
)

// MaxDepth bounds recursive checks of authz MsgExec. Unchecked levels could
// hide listed signers, so messages beyond the bound are refused for everyone.
// The app's own nested message validation already refuses MsgExec inside
// MsgExec; the bound also covers dispatch paths that skip that validation.
const MaxDepth = 6

var ErrLocked = errorsmod.Register("recoverylock", 1, "recovery lock")

// CommittedBlockFn returns the height and time of the last block whose
// EndBlock wrote to ctx's store (zero values when none is stored).
type CommittedBlockFn func(ctx sdk.Context) (height int64, blockTime time.Time)

type Lock struct {
	cfg            *Config
	cdc            codec.Codec
	addr           address.Codec
	distr          WithdrawAddrKeeper
	lastHeight     func() int64
	committedBlock CommittedBlockFn
}

// New returns the lock for cfg, or nil when cfg is nil (disabled
// configuration). The app wires no lock component for a nil Lock.
// lastHeight returns the last committed height and committedBlock reads the
// last committed block's height and time from state; both are used only in
// CheckTx when the check state has no header (after a restart).
func New(
	cfg *Config,
	cdc codec.Codec,
	addr address.Codec,
	distr WithdrawAddrKeeper,
	lastHeight func() int64,
	committedBlock CommittedBlockFn,
) *Lock {
	if cfg == nil {
		return nil
	}
	return &Lock{cfg: cfg, cdc: cdc, addr: addr, distr: distr, lastHeight: lastHeight, committedBlock: committedBlock}
}

// active uses the block header in consensus and the next height in CheckTx.
// In CheckTx (including memclob matching on the check state) the block time
// is the last committed block time, which is never later than the next block
// time, so CheckTx treats the lock as active for at least as long as
// consensus does. After a restart the check state has no header until the
// next commit: CheckTx then uses the last committed height and the block time
// stored for that height, and only when no time is stored for it does it
// treat the lock as active from the activation height on.
func (l *Lock) active(ctx sdk.Context) bool {
	return l.inWindow(ctx, l.cfg.activationHeight, l.cfg.expiryTime)
}

func (l *Lock) inWindow(ctx sdk.Context, activationHeight, expiryTime int64) bool {
	height, blockTime := ctx.BlockHeight(), ctx.BlockTime()
	if ctx.IsCheckTx() {
		if height == 0 && l.lastHeight != nil {
			height = l.lastHeight()
		}
		if blockTime.IsZero() && l.committedBlock != nil {
			// The read is not charged to the transaction's gas.
			storedHeight, storedTime := l.committedBlock(ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()))
			if storedHeight == height {
				blockTime = storedTime
			}
		}
		height++
		if blockTime.IsZero() {
			return height >= activationHeight
		}
	}
	return height >= activationHeight && (expiryTime == 0 || blockTime.Unix() < expiryTime)
}

// ActivationDigest returns the policy commitment for a finalized block inside the lock window.
func (l *Lock) ActivationDigest(height int64, blockTime time.Time) ([sha256.Size]byte, bool) {
	if l == nil || height < l.cfg.activationHeight || blockTime.Unix() >= l.cfg.expiryTime {
		return [sha256.Size]byte{}, false
	}
	return l.cfg.activationDigest, true
}

// checkMsg reports whether msg has a listed signer at any depth and returns
// an error when a listed signer's message breaks the rules.
func (l *Lock) checkMsg(ctx sdk.Context, msg sdk.Msg, depth int) (bool, error) {
	if depth > MaxDepth {
		return false, lockedf("message nesting deeper than %d", MaxDepth)
	}
	signers, _, err := l.cdc.GetMsgV1Signers(msg)
	if err != nil {
		return false, sdkerrors.ErrInvalidRequest.Wrap(err.Error())
	}
	involved := false
	for _, signer := range signers {
		if !l.cfg.isListed(signer) {
			continue
		}
		involved = true
		if depth > 0 {
			// Dispatch of wrapped messages has no fee payer (see Router), so
			// a listed signer inside MsgExec is refused here, before any fee
			// is charged, with the same verdict dispatch would give.
			return true, lockedf("listed accounts may act only in top-level messages")
		}
		if err := l.checkRule(ctx, msg, signer); err != nil {
			return true, ErrLocked.Wrap(err.Error())
		}
	}
	if exec, ok := msg.(*authz.MsgExec); ok {
		inner, err := exec.GetMessages()
		if err != nil {
			return involved, sdkerrors.ErrInvalidRequest.Wrap(err.Error())
		}
		for _, nested := range inner {
			listed, err := l.checkMsg(ctx, nested, depth+1)
			involved = involved || listed
			if err != nil {
				return involved, err
			}
		}
	}
	return involved, nil
}

// IsRefusal reports whether err is a refusal of the lock.
func (l *Lock) IsRefusal(err error) bool {
	return errors.Is(err, ErrLocked)
}

// OwnerLocked reports whether the lock is active and owner (a bech32 account
// address, as in a subaccount ID) is a listed wallet. An undecodable owner is
// not listed.
func (l *Lock) OwnerLocked(ctx sdk.Context, owner string) bool {
	if !l.active(ctx) {
		return false
	}
	b, err := l.addr.StringToBytes(owner)
	if err != nil {
		return false
	}
	return l.cfg.isListed(b)
}

// OrderLocked implements the clob match guard. While the lock is active, an
// order owned by a listed wallet may not take part in a match, except a
// liquidation taker (a protocol action whose prices the protocol bounds) and
// a close order taker (IsCloseOrder), which only a transaction co-signed by a
// fee payer can place: the ante rules apply when it is placed in CheckTx and
// again when a proposed operations queue carries its placement in DeliverTx.
// Orders placed before activation (long-term, conditional, TWAP) and every
// maker order of a listed owner stay unmatched.
func (l *Lock) OrderLocked(ctx sdk.Context, order clobtypes.MatchableOrder, taker bool) bool {
	if taker && order.IsLiquidation() {
		return false
	}
	if !l.OwnerLocked(ctx, order.GetSubaccountId().Owner) {
		return false
	}
	if o, ok := order.(*clobtypes.Order); ok && taker && IsCloseOrder(o) {
		return false
	}
	return true
}

func lockedf(format string, args ...any) error {
	return ErrLocked.Wrap(fmt.Sprintf(format, args...))
}
