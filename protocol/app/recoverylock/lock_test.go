package recoverylock

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app/config"
	"github.com/dydxprotocol/v4-chain/protocol/app/module"
	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	sendingtypes "github.com/dydxprotocol/v4-chain/protocol/x/sending/types"
	satypes "github.com/dydxprotocol/v4-chain/protocol/x/subaccounts/types"
	vaulttypes "github.com/dydxprotocol/v4-chain/protocol/x/vault/types"
)

const prefix = "dydx"

func init() {
	// The app sets the dydx prefixes at startup; message signer getters and
	// sdk address String methods use them.
	config.SetAddressPrefixes()
}

var ac = address.NewBech32Codec(prefix)

func testAddr(i byte) sdk.AccAddress { return bytes.Repeat([]byte{i}, 20) }

func str(t testing.TB, a sdk.AccAddress) string {
	s, err := ac.BytesToString(a)
	require.NoError(t, err)
	return s
}

// Addresses: 1 and 2 listed, 3 recovery of both, 5 to 12 fee payers (built
// in testLock), 20 unlisted.
var (
	wallet   = testAddr(1)
	wallet2  = testAddr(2)
	recovery = testAddr(3)
	other    = testAddr(20)
)

type fakeDistr struct{ withdraw map[string]sdk.AccAddress }

func (f fakeDistr) GetDelegatorWithdrawAddr(_ context.Context, del sdk.AccAddress) (sdk.AccAddress, error) {
	if w, ok := f.withdraw[string(del)]; ok {
		return w, nil
	}
	return del, nil
}

func (f fakeDistr) DeleteDelegatorWithdrawAddr(_ context.Context, del, _ sdk.AccAddress) error {
	delete(f.withdraw, string(del))
	return nil
}

func testCodec(t testing.TB) codec.Codec {
	reg, err := module.NewInterfaceRegistry(prefix, prefix+"valoper")
	require.NoError(t, err)
	banktypes.RegisterInterfaces(reg)
	stakingtypes.RegisterInterfaces(reg)
	distrtypes.RegisterInterfaces(reg)
	authz.RegisterInterfaces(reg)
	sendingtypes.RegisterInterfaces(reg)
	clobtypes.RegisterInterfaces(reg)
	vaulttypes.RegisterInterfaces(reg)
	return codec.NewProtoCodec(reg)
}

func testLock(t testing.TB, activation, expiry int64, distr WithdrawAddrKeeper) *Lock {
	t.Helper()
	listed := []byte(str(t, wallet) + "\n" + str(t, wallet2) + "\n")
	payers := []string{}
	for i := byte(5); i < 13; i++ {
		payers = append(payers, str(t, testAddr(i)))
	}
	p := params{
		RecoveryAddress:  str(t, recovery),
		FeePayers:        payers,
		ActivationHeight: activation,
		ExpiryTime:       expiry,
		ListCount:        2,
		ListSHA256:       fmt.Sprintf("%x", sha256.Sum256(listed)),
		TestValues:       true,
	}
	cfg, err := build(listed, p, ac, nil, true)
	require.NoError(t, err)
	if distr == nil {
		distr = fakeDistr{withdraw: map[string]sdk.AccAddress{}}
	}
	return New(cfg, testCodec(t), ac, distr, func() int64 { return 0 }, nil)
}

func ctxAt(height int64, unix int64, checkTx bool) sdk.Context {
	ctx := sdk.NewContext(nil, cmtproto.Header{Height: height}, checkTx, log.NewNopLogger())
	if unix != 0 {
		ctx = ctx.WithBlockTime(time.Unix(unix, 0))
	}
	return ctx
}

func TestWindow(t *testing.T) {
	l := testLock(t, 100, 5000, nil)
	for _, tc := range []struct {
		name    string
		height  int64
		unix    int64
		checkTx bool
		active  bool
	}{
		{"deliver before activation", 99, 1000, false, false},
		{"deliver at activation", 100, 1000, false, true},
		{"deliver before expiry", 200, 4999, false, true},
		{"deliver at expiry", 200, 5000, false, false},
		{"checkTx next height is activation", 99, 1000, true, true},
		{"checkTx next height before activation", 98, 1000, true, false},
		{"checkTx without block time", 99, 0, true, true},
		{"checkTx last block at expiry", 200, 5000, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.active, l.active(ctxAt(tc.height, tc.unix, tc.checkTx)))
		})
	}
	// CheckTx without a header after restart uses the last committed height.
	l.lastHeight = func() int64 { return 99 }
	require.True(t, l.active(ctxAt(0, 0, true)))
	l.lastHeight = func() int64 { return 98 }
	require.False(t, l.active(ctxAt(0, 0, true)))
}

func TestRules(t *testing.T) {
	distr := fakeDistr{withdraw: map[string]sdk.AccAddress{}}
	l := testLock(t, 1, 4102444800, distr)
	ctx := ctxAt(10, 1000, false)
	val := sdk.ValAddress(wallet).String()
	coins := sdk.NewCoins(sdk.NewCoin("adydx", sdkmath.NewInt(1)))
	sub := func(owner sdk.AccAddress) satypes.SubaccountId { return satypes.SubaccountId{Owner: str(t, owner)} }
	for _, tc := range []struct {
		name    string
		msg     sdk.Msg
		allowed bool
	}{
		{"send to recovery", &banktypes.MsgSend{FromAddress: str(t, wallet), ToAddress: str(t, recovery),
			Amount: coins}, true},
		{"send to self", &banktypes.MsgSend{FromAddress: str(t, wallet), ToAddress: str(t, wallet), Amount: coins}, false},
		{"send elsewhere", &banktypes.MsgSend{FromAddress: str(t, wallet), ToAddress: str(t, other), Amount: coins}, false},
		{"send to another wallet's recovery is still recovery", &banktypes.MsgSend{FromAddress: str(t, wallet2),
			ToAddress: str(t, recovery), Amount: coins}, true},
		{"multisend all to recovery", &banktypes.MsgMultiSend{
			Inputs:  []banktypes.Input{{Address: str(t, wallet), Coins: coins}},
			Outputs: []banktypes.Output{{Address: str(t, recovery), Coins: coins}}}, true},
		{"undelegate", &stakingtypes.MsgUndelegate{DelegatorAddress: str(t, wallet), ValidatorAddress: val,
			Amount: sdk.NewCoin("adydx", sdkmath.NewInt(1))}, true},
		{"withdraw reward", &distrtypes.MsgWithdrawDelegatorReward{DelegatorAddress: str(t, wallet),
			ValidatorAddress: val}, true},
		{"withdraw commission", &distrtypes.MsgWithdrawValidatorCommission{ValidatorAddress: val}, true},
		{"withdraw address self", &distrtypes.MsgSetWithdrawAddress{DelegatorAddress: str(t, wallet),
			WithdrawAddress: str(t, wallet)}, true},
		{"withdraw address recovery", &distrtypes.MsgSetWithdrawAddress{DelegatorAddress: str(t, wallet),
			WithdrawAddress: str(t, recovery)}, true},
		{"withdraw address other", &distrtypes.MsgSetWithdrawAddress{DelegatorAddress: str(t, wallet),
			WithdrawAddress: str(t, other)}, false},
		{"subaccount withdraw to self", &sendingtypes.MsgWithdrawFromSubaccount{Sender: sub(wallet),
			Recipient: str(t, wallet), Quantums: 1}, true},
		{"subaccount withdraw to recovery", &sendingtypes.MsgWithdrawFromSubaccount{Sender: sub(wallet),
			Recipient: str(t, recovery), Quantums: 1}, true},
		{"subaccount withdraw elsewhere", &sendingtypes.MsgWithdrawFromSubaccount{Sender: sub(wallet),
			Recipient: str(t, other), Quantums: 1}, false},
		{"subaccount transfer", &sendingtypes.MsgCreateTransfer{Transfer: &sendingtypes.Transfer{Sender: sub(wallet),
			Recipient: sub(recovery), Amount: 1}}, false},
		{"subaccount deposit", &sendingtypes.MsgDepositToSubaccount{Sender: str(t, wallet), Recipient: sub(wallet),
			Quantums: 1}, false},
		{"delegate", &stakingtypes.MsgDelegate{DelegatorAddress: str(t, wallet), ValidatorAddress: val,
			Amount: sdk.NewCoin("adydx", sdkmath.NewInt(1))}, false},
		{"place close order", &clobtypes.MsgPlaceOrder{Order: closeOrder(sub(wallet))}, true},
		{"place order not reduce-only", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet),
			func(o *clobtypes.Order) { o.ReduceOnly = false })}, false},
		{"place order good til cancelled", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet),
			func(o *clobtypes.Order) { o.TimeInForce = clobtypes.Order_TIME_IN_FORCE_UNSPECIFIED })}, false},
		{"place order post only", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet),
			func(o *clobtypes.Order) { o.TimeInForce = clobtypes.Order_TIME_IN_FORCE_POST_ONLY })}, false},
		{"place fill or kill close order", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet),
			func(o *clobtypes.Order) { o.TimeInForce = clobtypes.Order_TIME_IN_FORCE_FILL_OR_KILL })}, true},
		{"place long-term order", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet),
			func(o *clobtypes.Order) { o.OrderId.OrderFlags = clobtypes.OrderIdFlags_LongTerm })}, false},
		{"place conditional order", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet), func(o *clobtypes.Order) {
			o.OrderId.OrderFlags = clobtypes.OrderIdFlags_Conditional
			o.ConditionType = clobtypes.Order_CONDITION_TYPE_STOP_LOSS
			o.ConditionalOrderTriggerSubticks = 10
		})}, false},
		{"place twap order", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet), func(o *clobtypes.Order) {
			o.OrderId.OrderFlags = clobtypes.OrderIdFlags_Twap
			o.TwapParameters = &clobtypes.TwapParameters{Duration: 300, Interval: 30}
		})}, false},
		{"place order with condition type", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet),
			func(o *clobtypes.Order) { o.ConditionType = clobtypes.Order_CONDITION_TYPE_STOP_LOSS })}, false},
		{"place order with twap parameters", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet),
			func(o *clobtypes.Order) { o.TwapParameters = &clobtypes.TwapParameters{Duration: 300, Interval: 30} })}, false},
		{"place order with condition fields", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet),
			func(o *clobtypes.Order) { o.ConditionalOrderTriggerSubticks = 10 })}, false},
		{"place order with builder code", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet), func(o *clobtypes.Order) {
			o.BuilderCodeParameters = &clobtypes.BuilderCodeParameters{BuilderAddress: str(t, other), FeePpm: 1000}
		})}, false},
		{"place order with router", &clobtypes.MsgPlaceOrder{Order: editOrder(sub(wallet),
			func(o *clobtypes.Order) { o.OrderRouterAddress = str(t, other) })}, false},
		{"cancel order", &clobtypes.MsgCancelOrder{OrderId: clobtypes.OrderId{SubaccountId: sub(wallet)}}, true},
		{"batch cancel", &clobtypes.MsgBatchCancel{SubaccountId: sub(wallet)}, false},
		{"update leverage", &clobtypes.MsgUpdateLeverage{SubaccountId: func() *satypes.SubaccountId {
			s := sub(wallet)
			return &s
		}()}, false},
		{"megavault withdraw", &vaulttypes.MsgWithdrawFromMegavault{SubaccountId: sub(wallet)}, true},
		{"megavault deposit", &vaulttypes.MsgDepositToMegavault{SubaccountId: func() *satypes.SubaccountId {
			s := sub(wallet)
			return &s
		}()}, false},
		{"authz grant", func() sdk.Msg {
			m, err := authz.NewMsgGrant(wallet, other, authz.NewGenericAuthorization("/cosmos.bank.v1beta1.MsgSend"), nil)
			require.NoError(t, err)
			return m
		}(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			involved, err := l.checkMsg(ctx, tc.msg, 0)
			require.True(t, involved)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrLocked)
			}
		})
	}

	// Unlisted signers are not involved and never refused by the rules.
	involved, err := l.checkMsg(
		ctx,
		&banktypes.MsgSend{FromAddress: str(t, other), ToAddress: str(t, wallet), Amount: coins},
		0,
	)
	require.NoError(t, err)
	require.False(t, involved)

	// Undelegation and withdrawals need a safe withdraw address.
	distr.withdraw[string(wallet)] = other
	for _, msg := range []sdk.Msg{
		&stakingtypes.MsgUndelegate{DelegatorAddress: str(t, wallet), ValidatorAddress: val,
			Amount: sdk.NewCoin("adydx", sdkmath.NewInt(1))},
		&distrtypes.MsgWithdrawDelegatorReward{DelegatorAddress: str(t, wallet), ValidatorAddress: val},
		&distrtypes.MsgWithdrawValidatorCommission{ValidatorAddress: val},
	} {
		_, err := l.checkMsg(ctx, msg, 0)
		require.ErrorIs(t, err, ErrLocked)
	}
	distr.withdraw[string(wallet)] = recovery
	_, err = l.checkMsg(
		ctx,
		&distrtypes.MsgWithdrawDelegatorReward{DelegatorAddress: str(t, wallet), ValidatorAddress: val},
		0,
	)
	require.NoError(t, err)

	// Nested authz: a listed inner signer is found at depth and the bound
	// refuses deeper nesting for everyone.
	inner := &banktypes.MsgSend{FromAddress: str(t, wallet), ToAddress: str(t, other), Amount: coins}
	exec := authz.NewMsgExec(other, []sdk.Msg{inner})
	involved, err = l.checkMsg(ctx, &exec, 0)
	require.True(t, involved)
	require.ErrorIs(t, err, ErrLocked)
	var deep sdk.Msg = &banktypes.MsgSend{FromAddress: str(t, other), ToAddress: str(t, other), Amount: coins}
	for i := 0; i <= MaxDepth; i++ {
		e := authz.NewMsgExec(other, []sdk.Msg{deep})
		deep = &e
	}
	_, err = l.checkMsg(ctx, deep, 0)
	require.ErrorIs(t, err, ErrLocked)
}

func closeOrder(owner satypes.SubaccountId) clobtypes.Order {
	return clobtypes.Order{
		OrderId:      clobtypes.OrderId{SubaccountId: owner, OrderFlags: clobtypes.OrderIdFlags_ShortTerm},
		Side:         clobtypes.Order_SIDE_SELL,
		Quantums:     5,
		Subticks:     10,
		ReduceOnly:   true,
		TimeInForce:  clobtypes.Order_TIME_IN_FORCE_IOC,
		GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
	}
}

func editOrder(owner satypes.SubaccountId, edit func(*clobtypes.Order)) clobtypes.Order {
	o := closeOrder(owner)
	edit(&o)
	return o
}

func TestOrderLocked(t *testing.T) {
	l := testLock(t, 100, 4102444800, nil)
	active, before := ctxAt(100, 1, false), ctxAt(99, 1, false)
	owner := satypes.SubaccountId{Owner: str(t, wallet)}
	closing := closeOrder(owner)
	resting := editOrder(owner, func(o *clobtypes.Order) {
		o.OrderId.OrderFlags = clobtypes.OrderIdFlags_LongTerm
		o.TimeInForce = clobtypes.Order_TIME_IN_FORCE_UNSPECIFIED
	})
	conditionalIOC := editOrder(owner, func(o *clobtypes.Order) {
		o.OrderId.OrderFlags = clobtypes.OrderIdFlags_Conditional
		o.ConditionType = clobtypes.Order_CONDITION_TYPE_TAKE_PROFIT
		o.ConditionalOrderTriggerSubticks = 10
	})
	twapSuborder := editOrder(
		owner,
		func(o *clobtypes.Order) { o.OrderId.OrderFlags = clobtypes.OrderIdFlags_TwapSuborder },
	)
	unlisted := closeOrder(satypes.SubaccountId{Owner: str(t, other)})
	unlisted.ReduceOnly = false
	pair := clobtypes.ClobPair{Metadata: &clobtypes.ClobPair_PerpetualClobMetadata{
		PerpetualClobMetadata: &clobtypes.PerpetualClobMetadata{PerpetualId: 0}}}
	liquidation := clobtypes.NewLiquidationOrder(owner, pair, true, 5, 10)

	require.False(t, l.OrderLocked(active, &closing, true), "a close order may take")
	require.True(t, l.OrderLocked(active, &closing, false), "a listed order never makes")
	require.True(t, l.OrderLocked(active, &resting, true))
	require.True(t, l.OrderLocked(active, &resting, false))
	require.True(t, l.OrderLocked(active, &conditionalIOC, true), "a reduce-only IOC conditional order may not take")
	require.True(t, l.OrderLocked(active, &twapSuborder, true), "a reduce-only IOC TWAP suborder may not take")
	require.False(t, l.OrderLocked(active, liquidation, true), "liquidations stay allowed")
	require.False(t, l.OrderLocked(active, &unlisted, true))
	require.False(t, l.OrderLocked(active, &unlisted, false))
	require.False(t, l.OrderLocked(before, &resting, false), "inactive before activation")
	require.False(t, l.OrderLocked(before, &resting, true))
}

func TestOwnerLocked(t *testing.T) {
	l := testLock(t, 100, 4102444800, nil)
	require.False(t, l.OwnerLocked(ctxAt(99, 1, false), str(t, wallet)))
	require.True(t, l.OwnerLocked(ctxAt(100, 1, false), str(t, wallet)))
	require.True(t, l.OwnerLocked(ctxAt(99, 1, true), str(t, wallet)), "CheckTx evaluates the next height")
	require.False(t, l.OwnerLocked(ctxAt(100, 1, false), str(t, other)))
	require.False(t, l.OwnerLocked(ctxAt(100, 1, false), "not-an-address"))
	upper := bytes.ToUpper([]byte(str(t, wallet)))
	require.True(t, l.OwnerLocked(ctxAt(100, 1, false), string(upper)), "upper case bech32 is the same account")
}

func TestSendRestriction(t *testing.T) {
	l := testLock(t, 10, 4102444800, nil)
	restrict := l.SendRestriction()
	coins := sdk.NewCoins(sdk.NewCoin("adydx", sdkmath.NewInt(1)))
	active, inactive := ctxAt(10, 1, false), ctxAt(9, 1, false)
	_, err := restrict(active, wallet, other, coins)
	require.ErrorIs(t, err, ErrLocked)
	to, err := restrict(active, wallet, recovery, coins)
	require.NoError(t, err)
	require.Equal(t, recovery, to)
	_, err = restrict(active, other, wallet, coins)
	require.NoError(t, err)
	_, err = restrict(inactive, wallet, other, coins)
	require.NoError(t, err)
}

type fakeBank struct {
	stakingtypes.BankKeeper
	calls int
}

func (f *fakeBank) DelegateCoinsFromAccountToModule(context.Context, sdk.AccAddress, string, sdk.Coins) error {
	f.calls++
	return nil
}

func TestStakingBank(t *testing.T) {
	l := testLock(t, 10, 4102444800, nil)
	inner := &fakeBank{}
	b := StakingBank{BankKeeper: inner, L: l}
	require.ErrorIs(t, b.DelegateCoinsFromAccountToModule(ctxAt(10, 1, false), wallet, "bonded", nil), ErrLocked)
	require.NoError(t, b.DelegateCoinsFromAccountToModule(ctxAt(10, 1, false), other, "bonded", nil))
	require.NoError(t, b.DelegateCoinsFromAccountToModule(ctxAt(9, 1, false), wallet, "bonded", nil))
	require.Equal(t, 2, inner.calls)
}

type fakeSending struct {
	sendingtypes.SendingKeeper
	calls int
}

func (f *fakeSending) ProcessTransfer(sdk.Context, *sendingtypes.Transfer) error {
	f.calls++
	return nil
}

func TestSending(t *testing.T) {
	l := testLock(t, 10, 4102444800, nil)
	inner := &fakeSending{}
	s := Sending{SendingKeeper: inner, L: l}
	from := func(a sdk.AccAddress) *sendingtypes.Transfer {
		return &sendingtypes.Transfer{
			Sender:    satypes.SubaccountId{Owner: str(t, a)},
			Recipient: satypes.SubaccountId{Owner: str(t, other)},
		}
	}
	require.ErrorIs(t, s.ProcessTransfer(ctxAt(10, 1, false), from(wallet)), ErrLocked)
	require.NoError(t, s.ProcessTransfer(ctxAt(10, 1, false), from(other)))
	require.NoError(t, s.ProcessTransfer(ctxAt(9, 1, false), from(wallet)))
	require.Equal(t, 2, inner.calls)
}

type fakeRouter struct{ calls *int }

func (r fakeRouter) handler() baseapp.MsgServiceHandler {
	return func(sdk.Context, sdk.Msg) (*sdk.Result, error) {
		*r.calls++
		return &sdk.Result{}, nil
	}
}
func (r fakeRouter) Handler(sdk.Msg) baseapp.MsgServiceHandler         { return r.handler() }
func (r fakeRouter) HandlerByTypeURL(string) baseapp.MsgServiceHandler { return r.handler() }

func TestRouter(t *testing.T) {
	l := testLock(t, 10, 4102444800, nil)
	calls := 0
	r := Router{Inner: fakeRouter{calls: &calls}, L: l}
	coins := sdk.NewCoins(sdk.NewCoin("adydx", sdkmath.NewInt(1)))
	allowed := &banktypes.MsgSend{FromAddress: str(t, wallet), ToAddress: str(t, recovery), Amount: coins}
	unlisted := &banktypes.MsgSend{FromAddress: str(t, other), ToAddress: str(t, wallet), Amount: coins}
	// Dispatch refuses every listed signer, even for a message the rules
	// allow in a top-level transaction.
	_, err := r.Handler(allowed)(ctxAt(10, 1, false), allowed)
	require.ErrorIs(t, err, ErrLocked)
	_, err = r.HandlerByTypeURL(sdk.MsgTypeURL(allowed))(ctxAt(10, 1, false), allowed)
	require.ErrorIs(t, err, ErrLocked)
	exec := authz.NewMsgExec(other, []sdk.Msg{allowed})
	_, err = r.Handler(&exec)(ctxAt(10, 1, false), &exec)
	require.ErrorIs(t, err, ErrLocked)
	require.Equal(t, 0, calls)
	_, err = r.Handler(unlisted)(ctxAt(10, 1, false), unlisted)
	require.NoError(t, err)
	_, err = r.Handler(allowed)(ctxAt(9, 1, false), allowed)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
}

func TestStakingHooks(t *testing.T) {
	distr := fakeDistr{withdraw: map[string]sdk.AccAddress{string(wallet): other, string(wallet2): recovery}}
	l := testLock(t, 10, 4102444800, distr)
	h := StakingHooks{L: l}
	require.NoError(t, h.BeforeDelegationSharesModified(ctxAt(9, 1, false), wallet, nil))
	require.Equal(t, other, distr.withdraw[string(wallet)], "inactive: unchanged")
	require.NoError(t, h.BeforeDelegationSharesModified(ctxAt(10, 1, false), wallet2, nil))
	require.Equal(t, recovery, distr.withdraw[string(wallet2)], "safe address kept")
	require.NoError(t, h.AfterValidatorRemoved(ctxAt(10, 1, false), nil, sdk.ValAddress(wallet)))
	_, present := distr.withdraw[string(wallet)]
	require.False(t, present, "unsafe address reset to the wallet")
}

// TestWindowAfterRestart: CheckTx without a header (after a restart) uses
// the block time stored for the last committed height, so a node that
// restarts after the block at expiry committed treats the lock as expired
// like a node that kept running. Without a stored time for that height it
// treats the lock as active from the activation height on. DeliverTx never
// reads the stored time.
func TestWindowAfterRestart(t *testing.T) {
	l := testLock(t, 100, 5000, nil)
	l.lastHeight = func() int64 { return 200 }
	reads := 0
	stored := func(height, unix int64) CommittedBlockFn {
		return func(sdk.Context) (int64, time.Time) {
			reads++
			if unix == 0 {
				return height, time.Time{}
			}
			return height, time.Unix(unix, 0)
		}
	}
	for _, tc := range []struct {
		name   string
		fn     CommittedBlockFn
		active bool
	}{
		{"stored time at expiry", stored(200, 5000), false},
		{"stored time after expiry", stored(200, 6000), false},
		{"stored time before expiry", stored(200, 4999), true},
		{"stored height differs", stored(199, 6000), true},
		{"no stored time", stored(200, 0), true},
		{"no reader", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l.committedBlock = tc.fn
			require.Equal(t, tc.active, l.active(ctxAt(0, 0, true)))
		})
	}
	// Before activation the stored time does not activate the lock.
	l.lastHeight = func() int64 { return 98 }
	l.committedBlock = stored(98, 1000)
	require.False(t, l.active(ctxAt(0, 0, true)))
	// A header with a time, and DeliverTx, never read the stored time.
	reads = 0
	l.committedBlock = stored(200, 6000)
	require.True(t, l.active(ctxAt(200, 4999, true)))
	require.True(t, l.active(ctxAt(200, 4999, false)))
	require.Equal(t, 0, reads)
}

// TestNestedListedSigner: a listed signer inside MsgExec is refused even for
// a message the rules allow at the top level; unlisted nested messages pass.
func TestNestedListedSigner(t *testing.T) {
	l := testLock(t, 1, 4102444800, nil)
	ctx := ctxAt(10, 1000, false)
	coins := sdk.NewCoins(sdk.NewCoin("adydx", sdkmath.NewInt(1)))
	allowed := &banktypes.MsgSend{FromAddress: str(t, wallet), ToAddress: str(t, recovery), Amount: coins}
	involved, err := l.checkMsg(ctx, allowed, 0)
	require.True(t, involved)
	require.NoError(t, err)
	for _, grantee := range []sdk.AccAddress{other, testAddr(5), wallet2} {
		exec := authz.NewMsgExec(grantee, []sdk.Msg{allowed})
		involved, err = l.checkMsg(ctx, &exec, 0)
		require.True(t, involved)
		require.ErrorIs(t, err, ErrLocked)
		require.True(t, l.IsRefusal(err))
	}
	unlisted := authz.NewMsgExec(other, []sdk.Msg{
		&banktypes.MsgSend{FromAddress: str(t, other), ToAddress: str(t, wallet), Amount: coins}})
	involved, err = l.checkMsg(ctx, &unlisted, 0)
	require.False(t, involved)
	require.NoError(t, err)
	require.False(t, l.IsRefusal(fmt.Errorf("other")))
}

// TestCheckTxPolicyMalformedFeeGranter: a fee granter that is not a valid
// address makes the SDK getter panic. The policy does not panic on it: a
// transaction that involves no listed address passes, as it does without the
// lock, and a listed signer's transaction is refused like any fee grant.
func TestCheckTxPolicyMalformedFeeGranter(t *testing.T) {
	l := testLock(t, 1, 4102444800, nil)
	ctx := ctxAt(10, 1000, false)
	txConfig := authtx.NewTxConfig(l.cdc, authtx.DefaultSignModes)
	coins := sdk.NewCoins(sdk.NewCoin("adydx", sdkmath.NewInt(1)))
	build := func(from, to, payer sdk.AccAddress, granter string) sdk.Tx {
		b := txConfig.NewTxBuilder()
		require.NoError(t, b.SetMsgs(&banktypes.MsgSend{FromAddress: str(t, from), ToAddress: str(t, to), Amount: coins}))
		b.SetFeeAmount(coins)
		if payer != nil {
			b.SetFeePayer(payer)
		}
		raw, ok := b.(interface{ GetProtoTx() *txtypes.Tx })
		require.True(t, ok)
		raw.GetProtoTx().AuthInfo.Fee.Granter = granter
		return b.GetTx()
	}
	const malformed = "not-an-address"

	unlisted := build(other, other, nil, malformed)
	require.Panics(t, func() { unlisted.(sdk.FeeTx).FeeGranter() }, "the SDK getter panics on this granter")
	require.NoError(t, l.CheckTxPolicy(ctx, unlisted))

	payer := testAddr(5)
	require.NoError(t, l.CheckTxPolicy(ctx, build(wallet, recovery, payer, "")))
	for _, granter := range []string{malformed, str(t, other)} {
		err := l.CheckTxPolicy(ctx, build(wallet, recovery, payer, granter))
		require.ErrorIs(t, err, ErrLocked, granter)
		require.ErrorContains(t, err, "fee grants are not allowed", granter)
	}

	// A listed fee granter still involves the transaction.
	err := l.CheckTxPolicy(ctx, build(other, other, nil, str(t, wallet)))
	require.ErrorIs(t, err, ErrLocked)
}
