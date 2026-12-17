package recoverylock

import (
	"bytes"
	"context"

	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	accountpluslib "github.com/dydxprotocol/v4-chain/protocol/x/accountplus/lib"
	sendingtypes "github.com/dydxprotocol/v4-chain/protocol/x/sending/types"
)

func (l *Lock) SendRestriction() banktypes.SendRestrictionFn {
	return func(ctx context.Context, from, to sdk.AccAddress, amount sdk.Coins) (sdk.AccAddress, error) {
		sctx := sdk.UnwrapSDKContext(ctx)
		if !l.active(sctx) || !l.cfg.isListed(from) || l.cfg.isRecovery(from, to) {
			return to, nil
		}
		return nil, lockedf("coins of %s may only go to the recovery address", from)
	}
}

type Bank struct {
	bankkeeper.Keeper
	Accounts banktypes.AccountKeeper
	L        *Lock
}

func (b Bank) checkSend(ctx context.Context, from, to sdk.AccAddress, amount sdk.Coins) error {
	_, err := b.L.SendRestriction()(ctx, from, to, amount)
	return err
}

func (b Bank) SendCoins(ctx context.Context, from, to sdk.AccAddress, amount sdk.Coins) error {
	if err := b.checkSend(ctx, from, to, amount); err != nil {
		return err
	}
	return b.Keeper.SendCoins(ctx, from, to, amount)
}

func (b Bank) InputOutputCoins(ctx context.Context, input banktypes.Input, outputs []banktypes.Output) error {
	if err := b.checkOutputs(ctx, input, outputs); err != nil {
		return err
	}
	return b.Keeper.InputOutputCoins(ctx, input, outputs)
}

func (b Bank) checkOutputs(ctx context.Context, input banktypes.Input, outputs []banktypes.Output) error {
	if !b.L.active(sdk.UnwrapSDKContext(ctx)) {
		return nil
	}
	codec := b.Accounts.AddressCodec()
	from, err := codec.StringToBytes(input.Address)
	if err != nil {
		return err
	}
	if b.L.cfg.isListed(from) {
		for _, output := range outputs {
			to, err := codec.StringToBytes(output.Address)
			if err != nil {
				return err
			}
			if err := b.checkSend(ctx, from, to, output.Coins); err != nil {
				return err
			}
		}
	}
	return nil
}

type BankMessages struct {
	banktypes.MsgServer
	Bank Bank
}

func (m BankMessages) Send(ctx context.Context, msg *banktypes.MsgSend) (*banktypes.MsgSendResponse, error) {
	if m.Bank.L.OwnerLocked(sdk.UnwrapSDKContext(ctx), msg.FromAddress) {
		input := banktypes.Input{Address: msg.FromAddress, Coins: msg.Amount}
		if err := m.Bank.checkOutputs(
			ctx, input, []banktypes.Output{{Address: msg.ToAddress, Coins: msg.Amount}},
		); err != nil {
			return nil, err
		}
	}
	return m.MsgServer.Send(ctx, msg)
}

func (m BankMessages) MultiSend(
	ctx context.Context,
	msg *banktypes.MsgMultiSend,
) (*banktypes.MsgMultiSendResponse, error) {
	if len(msg.Inputs) == 1 && m.Bank.L.OwnerLocked(sdk.UnwrapSDKContext(ctx), msg.Inputs[0].Address) {
		if err := m.Bank.checkOutputs(ctx, msg.Inputs[0], msg.Outputs); err != nil {
			return nil, err
		}
	}
	return m.MsgServer.MultiSend(ctx, msg)
}

func (b Bank) CheckAccountToModule(ctx context.Context, from sdk.AccAddress, module string) error {
	return b.checkSend(ctx, from, b.Accounts.GetModuleAddress(module), nil)
}

func (b Bank) SendCoinsFromAccountToModule(
	ctx context.Context, from sdk.AccAddress, module string, amount sdk.Coins,
) error {
	if err := b.CheckAccountToModule(ctx, from, module); err != nil {
		return err
	}
	return b.Keeper.SendCoinsFromAccountToModule(ctx, from, module, amount)
}

func (b Bank) SendCoinsFromModuleToAccount(
	ctx context.Context, module string, to sdk.AccAddress, amount sdk.Coins,
) error {
	if err := b.checkSend(ctx, b.Accounts.GetModuleAddress(module), to, amount); err != nil {
		return err
	}
	return b.Keeper.SendCoinsFromModuleToAccount(ctx, module, to, amount)
}

func (b Bank) SendCoinsFromModuleToModule(ctx context.Context, from, to string, amount sdk.Coins) error {
	if err := b.checkSend(ctx, b.Accounts.GetModuleAddress(from), b.Accounts.GetModuleAddress(to), amount); err != nil {
		return err
	}
	return b.Keeper.SendCoinsFromModuleToModule(ctx, from, to, amount)
}

// StakingBank wraps the bank keeper given to x/staking. DelegateCoins does not
// apply the send restriction, so a new delegation from the balance of a
// listed address is rejected at the keeper boundary. The message rules
// stop redelegation and cancel unbonding in ante and message dispatch.
type StakingBank struct {
	stakingtypes.BankKeeper
	L *Lock
}

// DelegateCoinsFromAccountToModule applies the lock to the direct staking
// debit.
func (b StakingBank) DelegateCoinsFromAccountToModule(
	ctx context.Context,
	sender sdk.AccAddress,
	module string,
	amt sdk.Coins,
) error {
	l, sctx := b.L, sdk.UnwrapSDKContext(ctx)
	if l.active(sctx) && l.cfg.isListed(sender) {
		return lockedf("%s may not delegate", sender)
	}
	return b.BankKeeper.DelegateCoinsFromAccountToModule(ctx, sender, module, amt)
}

// Sending wraps the sending keeper given to the clob ante decorator and to
// x/vault. ProcessTransfer moves collateral between subaccounts inside the
// subaccounts ledger without a bank transfer, so the bank send restriction
// does not see it. While the lock is active, a transfer whose sender
// subaccount is owned by a listed wallet is refused. Every message that
// reaches these callers with a listed owner is already refused in ante; this
// is the keeper-level guard.
type Sending struct {
	sendingtypes.SendingKeeper
	L *Lock
}

// ProcessTransfer refuses a transfer out of a listed owner's subaccount.
func (s Sending) ProcessTransfer(ctx sdk.Context, transfer *sendingtypes.Transfer) error {
	if transfer != nil {
		if err := s.L.CheckTransferSource(ctx, transfer.Sender.Owner); err != nil {
			return err
		}
	}
	return s.SendingKeeper.ProcessTransfer(ctx, transfer)
}

func (l *Lock) CheckTransferSource(ctx sdk.Context, owner string) error {
	if l.OwnerLocked(ctx, owner) {
		return lockedf("subaccount transfers from %s are not allowed", owner)
	}
	return nil
}

func (l *Lock) CheckWithdrawal(ctx sdk.Context, owner string, recipient sdk.AccAddress) error {
	if !l.OwnerLocked(ctx, owner) {
		return nil
	}
	sender, err := l.addr.StringToBytes(owner)
	if err != nil {
		return err
	}
	if !bytes.Equal(sender, recipient) && !l.cfg.isRecovery(sender, recipient) {
		return lockedf("subaccount withdrawals from %s must go to the wallet or its recovery address", owner)
	}
	return nil
}

// Router wraps the message router held by the authz and ICA host keepers.
// BaseApp runs top-level messages on its original router after ante applies
// the rules and fee payer requirement.
//
// While the lock is active, the wrapper refuses every dispatched message that
// has a listed signer at any depth, even one the rules would allow. Dispatch
// has no fee payer: with an authz grant made before activation, any grantee
// could otherwise run allowed messages as a listed wallet without the
// recovery operator (for example fill all unbonding entries with tiny
// undelegations so the operator's undelegation fails). Listed wallets
// therefore act only in top level messages of transactions that pass the
// Decorator. Messages without a listed signer at any depth pass, except that
// errors of the check itself (nesting deeper than MaxDepth, undecodable
// wrapped messages) still refuse.
type Router struct {
	Inner baseapp.MessageRouter
	L     *Lock
}

// Handler returns the inner handler wrapped with the lock check.
func (r Router) Handler(msg sdk.Msg) baseapp.MsgServiceHandler { return r.wrap(r.Inner.Handler(msg)) }

// HandlerByTypeURL returns the inner handler wrapped with the lock check.
func (r Router) HandlerByTypeURL(typeURL string) baseapp.MsgServiceHandler {
	return r.wrap(r.Inner.HandlerByTypeURL(typeURL))
}

func (r Router) wrap(h baseapp.MsgServiceHandler) baseapp.MsgServiceHandler {
	if h == nil {
		return nil
	}
	return func(ctx sdk.Context, msg sdk.Msg) (*sdk.Result, error) {
		if r.L.active(ctx) {
			involved, err := r.L.checkMsg(ctx, msg, 0)
			if err != nil {
				return nil, err
			}
			if involved {
				return nil, lockedf("listed accounts may act only in transactions paid by a fee payer")
			}
		}
		return h(ctx, msg)
	}
}

// Decorator is the ante decorator. The app runs it in the clob branch and in
// the branch for all other signed transactions, after the per-account and
// global CheckTx locks are taken and before fee deduction, signature
// verification and the clob decorator. The clob keeper also runs the full
// ante handler on every short-term order placement of a proposed operations
// queue, so the decorator applies to those placements in DeliverTx too.
// BaseApp discards ante state on error, so a refused transaction is not
// charged a fee and does not use a sequence number.
type Decorator struct{ L *Lock }

// AnteHandle applies CheckTxPolicy and then calls next.
func (d Decorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if err := d.L.CheckTxPolicy(ctx, tx); err != nil {
		return ctx, err
	}
	return next(ctx, tx, simulate)
}

// CheckTxPolicy rejects, while the lock is active, a transaction that
// involves a listed address (as signer of a message at any depth, as fee
// payer or as fee granter) unless every message with a listed signer is a
// top-level message that is allowed, the fee is paid by one of the
// configured fee payers without a fee granter and is not zero, and the
// transaction does not select smart account authenticators. It checks the
// policy only: signatures are verified by the ante handler. The clob keeper
// also applies it to every short-term order placement it replays from the
// operations queue on the check state, so a placement admitted before
// activation is dropped there unless it meets the policy.
func (l *Lock) CheckTxPolicy(ctx sdk.Context, tx sdk.Tx) error {
	if !l.active(ctx) {
		return nil
	}
	msgs := tx.GetMsgs()
	if len(msgs) == 0 {
		// Nothing to check, and FeePayer() would panic on an empty signer
		// list. The app's message type check refuses transactions without
		// messages before this decorator runs.
		return nil
	}
	involved := false
	for _, m := range msgs {
		sub, err := l.checkMsg(ctx, m, 0)
		if err != nil {
			return err
		}
		involved = involved || sub
	}
	feeTx, ok := tx.(sdk.FeeTx)
	if !ok {
		if involved {
			return lockedf("transaction without fee information")
		}
		return nil
	}
	payer := feeTx.FeePayer()
	granter, granterSet := feeGranter(feeTx)
	if l.cfg.isListed(payer) || l.cfg.isListed(granter) {
		involved = true
	}
	if !involved {
		return nil
	}
	if !l.cfg.isFeePayer(payer) {
		return lockedf("fee must be paid by one of the configured fee payers")
	}
	if granterSet {
		return lockedf("fee grants are not allowed")
	}
	if feeTx.GetFee().IsZero() {
		return lockedf("fee must not be zero")
	}
	if selected, _ := accountpluslib.HasSelectedAuthenticatorTxExtensionSpecified(tx, l.cdc); selected {
		return lockedf("smart account authenticators are not allowed")
	}
	return nil
}

// feeGranter returns the transaction's fee granter and whether one is set.
// The SDK getter panics on a granter that is not a valid address, which
// ValidateBasic does not check and the clob ante branch never reads. Such a
// granter is set but is no account, so it is returned as nil: a transaction
// that involves no listed address passes as it did before the lock, and the
// replay of the operations queue is not cut short by the panic.
func feeGranter(feeTx sdk.FeeTx) (granter []byte, set bool) {
	defer func() {
		if recover() != nil {
			granter, set = nil, true
		}
	}()
	granter = feeTx.FeeGranter()
	return granter, len(granter) != 0
}
