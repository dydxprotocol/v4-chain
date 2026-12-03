package keeper

import (
	"context"
	"encoding/json"
	"fmt"

	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/math"
	transfertypes "github.com/cosmos/ibc-go/v8/modules/apps/transfer/types"
	"github.com/dydxprotocol/v4-chain/protocol/x/canonicalusdc/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// forwardMemoKey is the top-level memo key that packet-forward-middleware
// reads its forwarding instruction from.
const forwardMemoKey = "forward"

type transferAuthorizationKey struct{}

type TransferDecorator struct {
	keeper *Keeper
}

func NewTransferDecorator(keeper *Keeper) transfertypes.MsgServer {
	return TransferDecorator{keeper: keeper}
}

var _ transfertypes.MsgServer = TransferDecorator{}

func (d TransferDecorator) Transfer(
	goCtx context.Context,
	msg *transfertypes.MsgTransfer,
) (*transfertypes.MsgTransferResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	controls := d.keeper.GetControls(ctx)
	if msg == nil || msg.Token.Denom != controls.LogicalDenom || controls.Mode == types.Mode_MODE_DISABLED {
		return d.keeper.TransferMsgServer().Transfer(goCtx, msg)
	}
	if controls.Mode == types.Mode_MODE_PAUSED {
		return nil, types.ErrPaused
	}
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}
	if msg.SourcePort != transfertypes.PortID {
		return nil, errorsmod.Wrap(types.ErrUnsupportedChannel, "canonical transfers require the transfer port")
	}
	amount := msg.Token.Amount
	if !amount.IsPositive() {
		return nil, types.ErrInvalidAmount
	}
	sender, err := sdk.AccAddressFromBech32(msg.Sender)
	if err != nil {
		return nil, err
	}
	route, err := routeOf(controls, msg.SourceChannel)
	if err != nil {
		return nil, err
	}
	if err := d.checkWithdrawal(ctx, controls, route, msg.Memo); err != nil {
		return nil, err
	}
	if route == types.Route_ROUTE_INJECTIVE {
		return d.transferInjective(ctx, controls, msg, sender, amount)
	}
	return d.transferNoble(ctx, controls, msg, sender, amount)
}

func (d TransferDecorator) UpdateParams(
	ctx context.Context,
	msg *transfertypes.MsgUpdateParams,
) (*transfertypes.MsgUpdateParamsResponse, error) {
	return d.keeper.TransferMsgServer().UpdateParams(ctx, msg)
}

func routeOf(controls types.Controls, channel string) (types.Route, error) {
	switch channel {
	case controls.InjectiveChannel:
		return types.Route_ROUTE_INJECTIVE, nil
	case controls.NobleChannel:
		return types.Route_ROUTE_NOBLE, nil
	default:
		return types.Route_ROUTE_UNSPECIFIED, errorsmod.Wrap(types.ErrUnsupportedChannel, channel)
	}
}

// checkWithdrawal applies the admission rules that need no ledger access,
// before any state moves or a packet is sent.
func (d TransferDecorator) checkWithdrawal(
	ctx sdk.Context,
	controls types.Controls,
	route types.Route,
	memo string,
) error {
	if route == types.Route_ROUTE_NOBLE && !controls.NobleWithdrawalsEnabled {
		return types.ErrNobleWithdrawalsDisabled
	}
	if err := checkMemo(route, memo); err != nil {
		return err
	}
	if d.keeper.PendingCount(ctx) >= controls.MaxPendingSettlements {
		return types.ErrPendingLimit
	}
	return nil
}

// checkMemo rejects memos that the destination chain acts on.
//
// An Injective-route packet is sent by the module account, so a memo-triggered
// call on Injective would run under one identity shared by every canonical
// withdrawer. That route carries no memo at all.
//
// A Noble-route packet keeps the user's own sender, so only a packet-forward
// instruction is rejected: the acknowledgement of a forwarded packet is held
// until the next hop settles, which keeps its pending settlement open for as
// long as the sender chooses.
func checkMemo(route types.Route, memo string) error {
	if memo == "" {
		return nil
	}
	if route == types.Route_ROUTE_INJECTIVE {
		return errorsmod.Wrap(types.ErrMemoNotAllowed, "the Injective route carries no memo")
	}
	if hasForwardKey(memo) {
		return errorsmod.Wrap(types.ErrMemoNotAllowed, "packet forwarding")
	}
	return nil
}

// hasForwardKey decodes the memo the way packet-forward-middleware does: as a
// JSON object whose top-level keys are matched exactly.
func hasForwardKey(memo string) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(memo), &fields); err != nil {
		return false
	}
	_, found := fields[forwardMemoKey]
	return found
}

func (d TransferDecorator) transferInjective(
	ctx sdk.Context,
	controls types.Controls,
	msg *transfertypes.MsgTransfer,
	sender sdk.AccAddress,
	amount math.Int,
) (*transfertypes.MsgTransferResponse, error) {
	ledger := d.keeper.GetLedger(ctx)
	var err error
	if ledger.InjectiveBacking, err = subtract(ledger.InjectiveBacking, amount); err != nil {
		return nil, err
	}
	if ledger.PendingInjective, err = add(ledger.PendingInjective, amount); err != nil {
		return nil, err
	}
	if ledger, err = d.keeper.addRefillable(ctx, ledger, controls.LogicalDenom, amount); err != nil {
		return nil, err
	}

	if guard := d.keeper.accountToModuleGuard; guard != nil {
		if err := guard(ctx, sender, types.ModuleName); err != nil {
			return nil, err
		}
	}

	cacheCtx, write := ctx.CacheContext()
	// The physical packet carries the Injective denom, so x/ratelimit does not
	// charge it against logical USDC capacity.
	if err := d.keeper.ratelimitKeeper.ProcessWithdrawal(cacheCtx, controls.LogicalDenom, amount.BigInt()); err != nil {
		return nil, err
	}
	coins := sdk.NewCoins(sdk.NewCoin(controls.LogicalDenom, amount))
	if err := d.keeper.bankKeeper.SendCoinsFromAccountToModule(cacheCtx, sender, types.ModuleName, coins); err != nil {
		return nil, err
	}
	physical := *msg
	physical.Token = sdk.NewCoin(controls.InjectiveDenom, amount)
	physical.Sender = types.ModuleAddress.String()
	authorizedCtx := cacheCtx.WithValue(transferAuthorizationKey{}, true)
	response, err := d.keeper.TransferMsgServer().Transfer(authorizedCtx, &physical)
	if err != nil {
		return nil, err
	}
	pending := newPending(
		types.Route_ROUTE_INJECTIVE, controls, msg, sender, response.Sequence, controls.InjectiveDenom, amount,
	)
	if err := d.keeper.SetPending(cacheCtx, pending); err != nil {
		return nil, err
	}
	if err := d.keeper.SetLedger(cacheCtx, ledger); err != nil {
		return nil, err
	}
	emitLogicalTransfer(cacheCtx, msg)
	emitPending(cacheCtx, pending, amount)
	write()
	return response, nil
}

func (d TransferDecorator) transferNoble(
	ctx sdk.Context,
	controls types.Controls,
	msg *transfertypes.MsgTransfer,
	sender sdk.AccAddress,
	amount math.Int,
) (*transfertypes.MsgTransferResponse, error) {
	ledger := d.keeper.GetLedger(ctx)
	var err error
	if ledger.NobleBacking, err = subtract(ledger.NobleBacking, amount); err != nil {
		return nil, err
	}
	if ledger.PendingNoble, err = add(ledger.PendingNoble, amount); err != nil {
		return nil, err
	}
	cacheCtx, write := ctx.CacheContext()
	authorizedCtx := cacheCtx.WithValue(transferAuthorizationKey{}, true)
	response, err := d.keeper.TransferMsgServer().Transfer(authorizedCtx, msg)
	if err != nil {
		return nil, err
	}
	pending := newPending(types.Route_ROUTE_NOBLE, controls, msg, sender, response.Sequence, controls.LogicalDenom, amount)
	if err := d.keeper.SetPending(cacheCtx, pending); err != nil {
		return nil, err
	}
	if err := d.keeper.SetLedger(cacheCtx, ledger); err != nil {
		return nil, err
	}
	emitPending(cacheCtx, pending, amount)
	write()
	return response, nil
}

// newPending records the sender in the canonical Bech32 form that ICS20 writes
// into packet data, which validatePendingPacket compares against.
func newPending(
	route types.Route,
	controls types.Controls,
	msg *transfertypes.MsgTransfer,
	sender sdk.AccAddress,
	sequence uint64,
	physicalDenom string,
	amount math.Int,
) types.PendingSettlement {
	return types.PendingSettlement{
		Route:            route,
		SourceChannel:    msg.SourceChannel,
		Sequence:         sequence,
		Sender:           sender.String(),
		LogicalReceiver:  msg.Receiver,
		PhysicalReceiver: msg.Receiver,
		LogicalDenom:     controls.LogicalDenom,
		PhysicalDenom:    physicalDenom,
		Amount:           types.NewAmount(amount),
	}
}

// emitLogicalTransfer emits the ICS20 transfer event for the user's logical
// withdrawal on the Injective route. The inner transfer emits a second one for
// the physical packet, which names the module account as sender.
func emitLogicalTransfer(ctx sdk.Context, msg *transfertypes.MsgTransfer) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(
		transfertypes.EventTypeTransfer,
		sdk.NewAttribute(sdk.AttributeKeySender, msg.Sender),
		sdk.NewAttribute(transfertypes.AttributeKeyReceiver, msg.Receiver),
		sdk.NewAttribute(transfertypes.AttributeKeyAmount, msg.Token.Amount.String()),
		sdk.NewAttribute(transfertypes.AttributeKeyDenom, msg.Token.Denom),
		sdk.NewAttribute(transfertypes.AttributeKeyMemo, msg.Memo),
	))
}

func emitPending(ctx sdk.Context, pending types.PendingSettlement, amount math.Int) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(
		types.EventTypeCanonicalTransfer,
		sdk.NewAttribute(types.AttributeKeyRoute, pending.Route.String()),
		sdk.NewAttribute(types.AttributeKeyLogicalDenom, pending.LogicalDenom),
		sdk.NewAttribute(types.AttributeKeyPhysicalDenom, pending.PhysicalDenom),
		sdk.NewAttribute(types.AttributeKeySourceChannel, pending.SourceChannel),
		sdk.NewAttribute(types.AttributeKeySequence, fmt.Sprint(pending.Sequence)),
		sdk.NewAttribute(transfertypes.AttributeKeyAmount, amount.String()),
		sdk.NewAttribute(sdk.AttributeKeySender, pending.Sender),
		sdk.NewAttribute(transfertypes.AttributeKeyReceiver, pending.LogicalReceiver),
		sdk.NewAttribute(types.AttributeKeyPending, "true"),
	))
}

// emitSettlement reports the final outcome of a withdrawal, keyed by the same
// channel and sequence as its canonical_usdc_transfer event.
func emitSettlement(ctx sdk.Context, settled types.PendingSettlement, amount math.Int, outcome string) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(
		types.EventTypeSettlement,
		sdk.NewAttribute(types.AttributeKeyRoute, settled.Route.String()),
		sdk.NewAttribute(types.AttributeKeyLogicalDenom, settled.LogicalDenom),
		sdk.NewAttribute(types.AttributeKeyPhysicalDenom, settled.PhysicalDenom),
		sdk.NewAttribute(types.AttributeKeySourceChannel, settled.SourceChannel),
		sdk.NewAttribute(types.AttributeKeySequence, fmt.Sprint(settled.Sequence)),
		sdk.NewAttribute(transfertypes.AttributeKeyAmount, amount.String()),
		sdk.NewAttribute(sdk.AttributeKeySender, settled.Sender),
		sdk.NewAttribute(transfertypes.AttributeKeyReceiver, settled.LogicalReceiver),
		sdk.NewAttribute(types.AttributeKeyOutcome, outcome),
	))
}
