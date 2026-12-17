package recoverylock

import (
	"bytes"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	sendingtypes "github.com/dydxprotocol/v4-chain/protocol/x/sending/types"
	vaulttypes "github.com/dydxprotocol/v4-chain/protocol/x/vault/types"
)

// checkRule runs only for a listed signer. The codec derives signer bytes from
// the same fields used to authenticate the transaction, including validator
// operator addresses for commission withdrawals and the subaccount owner for
// subaccount withdrawals.
func (l *Lock) checkRule(ctx sdk.Context, msg sdk.Msg, signer []byte) error {
	switch m := msg.(type) {
	case *banktypes.MsgSend:
		return l.checkDestination(m.ToAddress, signer, false)
	case *banktypes.MsgMultiSend:
		for _, output := range m.Outputs {
			if err := l.checkDestination(output.Address, signer, false); err != nil {
				return err
			}
		}
		return nil
	case *stakingtypes.MsgUndelegate, *distrtypes.MsgWithdrawDelegatorReward, *distrtypes.MsgWithdrawValidatorCommission:
		withdraw, err := l.distr.GetDelegatorWithdrawAddr(ctx, signer)
		if err != nil {
			return err
		}
		if !bytes.Equal(withdraw, signer) && !l.cfg.isRecovery(signer, withdraw) {
			return fmt.Errorf("set the withdraw address to the wallet or its recovery address first")
		}
		return nil
	case *distrtypes.MsgSetWithdrawAddress:
		return l.checkDestination(m.WithdrawAddress, signer, true)
	case *sendingtypes.MsgWithdrawFromSubaccount:
		// The signer is the owner of the source subaccount. The subaccounts
		// module pays the recipient from its own module account, which the
		// bank send restriction does not see, so the recipient is checked
		// here.
		return l.checkDestination(m.Recipient, signer, true)
	case *vaulttypes.MsgWithdrawFromMegavault:
		// Redeems the signer's own megavault shares into the signer's own
		// subaccount (the signer is the subaccount owner), with the
		// slippage bound the recovery operator sets.
		return nil
	case *clobtypes.MsgCancelOrder:
		// Cancels one of the signer's own orders; moves nothing.
		return nil
	case *clobtypes.MsgPlaceOrder:
		if !IsCloseOrder(&m.Order) {
			return fmt.Errorf("a listed signer may only place short-term reduce-only IOC or FOK orders " +
				"without builder code, order router, TWAP or condition")
		}
		return nil
	default:
		return fmt.Errorf("message %s is not allowed for a listed signer", sdk.MsgTypeURL(msg))
	}
}

func (l *Lock) checkDestination(destination string, signer []byte, allowSelf bool) error {
	addr, err := l.addr.StringToBytes(destination)
	if err != nil {
		return err
	}
	if l.cfg.isRecovery(signer, addr) || (allowSelf && bytes.Equal(signer, addr)) {
		return nil
	}
	return fmt.Errorf("destination %s is outside the allowed addresses for this message", destination)
}

// IsCloseOrder reports whether order can only close or reduce an existing
// position: a short-term order (it lives at most 20 blocks, so one placed
// before activation cannot be matched after it without passing the ante
// rules again), reduce-only (the clob refuses fills that would grow or flip
// the position, in DeliverTx too), immediate-or-cancel or fill-or-kill (it
// never rests, so it is only ever a taker), with no builder code or order
// router fee recipient, no TWAP parameters and no condition. Its limit price,
// set by the recovery operator, bounds every fill. Conditional and TWAP
// orders (which the protocol can match long after placement) never qualify.
func IsCloseOrder(order *clobtypes.Order) bool {
	return order.OrderId.IsShortTermOrder() &&
		order.IsReduceOnly() &&
		order.RequiresImmediateExecution() &&
		order.ConditionType == clobtypes.Order_CONDITION_TYPE_UNSPECIFIED &&
		order.ConditionalOrderTriggerSubticks == 0 &&
		order.TwapParameters == nil &&
		order.BuilderCodeParameters == nil &&
		order.OrderRouterAddress == ""
}
