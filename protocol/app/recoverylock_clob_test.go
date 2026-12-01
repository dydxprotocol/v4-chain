//go:build recoverylock_test

package app_test

import (
	"math/big"
	"testing"
	"time"

	abcitypes "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
	"github.com/dydxprotocol/v4-chain/protocol/daemons/liquidation/api"
	"github.com/dydxprotocol/v4-chain/protocol/dtypes"
	"github.com/dydxprotocol/v4-chain/protocol/lib"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	clobtestutils "github.com/dydxprotocol/v4-chain/protocol/testutil/clob"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	testtx "github.com/dydxprotocol/v4-chain/protocol/testutil/tx"
	testutil "github.com/dydxprotocol/v4-chain/protocol/testutil/util"
	accountplustypes "github.com/dydxprotocol/v4-chain/protocol/x/accountplus/types"
	affiliatestypes "github.com/dydxprotocol/v4-chain/protocol/x/affiliates/types"
	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	delaymsgtypes "github.com/dydxprotocol/v4-chain/protocol/x/delaymsg/types"
	epochstypes "github.com/dydxprotocol/v4-chain/protocol/x/epochs/types"
	feetiertypes "github.com/dydxprotocol/v4-chain/protocol/x/feetiers/types"
	perptypes "github.com/dydxprotocol/v4-chain/protocol/x/perpetuals/types"
	sendingtypes "github.com/dydxprotocol/v4-chain/protocol/x/sending/types"
	satypes "github.com/dydxprotocol/v4-chain/protocol/x/subaccounts/types"
	vaulttypes "github.com/dydxprotocol/v4-chain/protocol/x/vault/types"
)

func cosigned(msgs ...sdk.Msg) txOpts {
	return txOpts{msgs: msgs, payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}}
}

func alone(msgs ...sdk.Msg) txOpts {
	return txOpts{msgs: msgs, signers: []sdk.AccAddress{listed}}
}

// TestRecoveryLockClobCancellations: orders of a listed wallet placed before
// activation are cancelled after it only by a co-signed cancel. A short-term
// cancel removes only its target from the book in CheckTx, is not repeated
// by Recheck, and simulation passes the lock and does not touch the book. Stateful cancels
// (long-term, conditional, TWAP parent) take effect in the block; the TWAP
// cancel removes its pending trigger and in-flight child and no further
// child is generated.
func TestRecoveryLockClobCancellations(t *testing.T) {
	const activation = 5
	tApp := newLockApp(t, activation, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	start := tApp.GetHeader().Time
	short := clobtypes.Order{
		OrderId: clobtypes.OrderId{SubaccountId: constants.Alice_Num0, ClientId: 50, ClobPairId: 0},
		Side:    clobtypes.Order_SIDE_BUY, Quantums: 5, Subticks: 10,
		GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
	}
	other := short
	other.OrderId.ClientId = 51
	long := aliceRestingBuy
	conditional := constants.ConditionalOrder_Alice_Num0_Id0_Clob0_Buy5_Price10_GTBT5_SL_15
	conditional.GoodTilOneof = &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: 100}
	twap := clobtypes.Order{
		OrderId: clobtypes.OrderId{SubaccountId: constants.Alice_Num0, ClientId: 52,
			OrderFlags: clobtypes.OrderIdFlags_Twap, ClobPairId: 0},
		TwapParameters: &clobtypes.TwapParameters{Duration: 300, Interval: 30},
		Side:           clobtypes.Order_SIDE_BUY, Quantums: 100_000, Subticks: 10,
		GoodTilOneof: &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: 1000},
	}
	// At most two stateful placements per block for one account.
	for _, o := range []clobtypes.Order{short, other, long, conditional} {
		res := placeOrder(t, ctx, tApp, o)
		require.True(t, res.IsOK(), "%v: %s", o.OrderId, res.Log)
	}
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{BlockTime: start.Add(time.Second)})
	res := placeOrder(t, ctx, tApp, twap)
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{BlockTime: start.Add(time.Second)})
	_, found := tApp.App.ClobKeeper.GetTwapOrderPlacement(ctx, twap.OrderId)
	require.True(t, found)
	child := twap.OrderId
	child.OrderFlags = clobtypes.OrderIdFlags_TwapSuborder
	memclob := tApp.App.ClobKeeper.MemClob

	// Short-term cancel (CheckTx evaluates height 5: active).
	cancelShort := clobtypes.NewMsgCancelOrderShortTerm(short.OrderId, 20)
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, alone(cancelShort)))
	requireLocked(t, res.Codespace, res.Code, res.Log)
	cancelTx := signedTx(t, ctx, tApp.App, cosigned(cancelShort))
	// The cancel handler runs only in DeliverTx, so simulation passes the
	// lock and then fails natively in the handler, without touching the book.
	_, _, err := tApp.App.Simulate(cancelTx)
	require.NotErrorIs(t, err, recoverylock.ErrLocked)
	_, found = memclob.GetOrder(short.OrderId)
	require.True(t, found, "simulation does not cancel")
	res = checkTx(tApp, cancelTx)
	require.True(t, res.IsOK(), res.Log)
	_, found = memclob.GetOrder(short.OrderId)
	require.False(t, found, "cancelled in CheckTx")
	_, found = memclob.GetOrder(other.OrderId)
	require.True(t, found, "only the target is cancelled")
	rec := recheck(tApp, cancelTx)
	require.True(t, rec.IsOK(), rec.Log)
	_, found = memclob.GetOrder(other.OrderId)
	require.True(t, found, "Recheck does not repeat the cancel")

	// Stateful cancels: refused alone, co-signed they take effect.
	cancels := []sdk.Msg{
		clobtypes.NewMsgCancelOrderStateful(long.OrderId, 100),
		clobtypes.NewMsgCancelOrderStateful(conditional.OrderId, 100),
		clobtypes.NewMsgCancelOrderStateful(twap.OrderId, 1000),
	}
	for i, c := range cancels {
		res := checkTx(tApp, signedTx(t, ctx, tApp.App, alone(c)))
		requireLocked(t, res.Codespace, res.Code, res.Log)
		tx := signedTx(t, ctx, tApp.App, cosigned(c))
		_, _, err := tApp.App.Simulate(tx)
		require.NotErrorIs(t, err, recoverylock.ErrLocked)
		res = checkTx(tApp, tx)
		require.True(t, res.IsOK(), res.Log)
		ctx = tApp.AdvanceToBlock(uint32(activation+i), testapp.AdvanceToBlockOptions{
			BlockTime: start.Add(time.Duration(2+i) * time.Second)})
	}
	state := committed(tApp)
	_, found = tApp.App.ClobKeeper.GetLongTermOrderPlacement(state, long.OrderId)
	require.False(t, found)
	_, found = tApp.App.ClobKeeper.GetUntriggeredConditionalOrderPlacement(state, conditional.OrderId)
	require.False(t, found)
	_, found = tApp.App.ClobKeeper.GetTwapOrderPlacement(state, twap.OrderId)
	require.False(t, found)
	_, _, found = tApp.App.ClobKeeper.GetTwapTriggerPlacement(state, child)
	require.False(t, found, "no pending trigger")
	tApp.AdvanceToBlock(activation+4, testapp.AdvanceToBlockOptions{BlockTime: start.Add(2 * time.Minute)})
	_, found = memclob.GetOrder(child)
	require.False(t, found, "no child in flight or generated later")
	_, _, found = tApp.App.ClobKeeper.GetTwapTriggerPlacement(committed(tApp), child)
	require.False(t, found)
}

// TestRecoveryLockClobGuardedFills: listed stateful placements are refused in
// CheckTx, simulation and DeliverTx before anything is stored. A non-close
// taker of a listed owner that reaches the match guard does not fill, a
// listed maker does not fill against a liquidation, deprecated FOK is refused
// at top level and inside proposed operations with zero fills. A co-signed
// close respects its limit price and reduce-only (a second close after the
// position is gone fills nothing), and the fee split of a close with an
// affiliate is the same with and without the lock.
func TestRecoveryLockClobGuardedFills(t *testing.T) {
	t.Run("stateful placements", func(t *testing.T) {
		tApp := newLockAppWith(t, 3, farExpiry, closeGenesis)
		ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
		twap := clobtypes.Order{
			OrderId: clobtypes.OrderId{SubaccountId: constants.Alice_Num0, ClientId: 60,
				OrderFlags: clobtypes.OrderIdFlags_Twap, ClobPairId: 0},
			TwapParameters: &clobtypes.TwapParameters{Duration: 300, Interval: 30},
			Side:           clobtypes.Order_SIDE_SELL, Quantums: 10, Subticks: 10,
			GoodTilOneof: &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: 1000},
		}
		conditional := constants.ConditionalOrder_Alice_Num0_Id0_Clob0_Buy5_Price10_GTBT5_SL_15
		conditional.GoodTilOneof = &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: 100}
		var txs [][]byte
		for _, o := range []clobtypes.Order{aliceRestingBuy, conditional, twap} {
			tx := signedTx(t, ctx, tApp.App, cosigned(clobtypes.NewMsgPlaceOrder(o)))
			res := checkTx(tApp, tx)
			requireLocked(t, res.Codespace, res.Code, res.Log)
			_, _, err := tApp.App.Simulate(tx)
			requireLockedErr(t, err)
			txs = append(txs, tx)
		}
		_, results := deliverOnly(t, tApp, 3, append([][]byte{constants.ValidEmptyMsgProposedOperationsTxBytes},
			append(txs, constants.EmptyMsgAddPremiumVotesTxBytes)...)...)
		for _, r := range results[1:4] {
			requireLocked(t, r.Codespace, r.Code, r.Log)
		}
		state := committed(tApp)
		_, found := tApp.App.ClobKeeper.GetLongTermOrderPlacement(state, aliceRestingBuy.OrderId)
		require.False(t, found)
		_, found = tApp.App.ClobKeeper.GetUntriggeredConditionalOrderPlacement(state, conditional.OrderId)
		require.False(t, found)
		_, found = tApp.App.ClobKeeper.GetTwapOrderPlacement(state, twap.OrderId)
		require.False(t, found)
	})

	t.Run("match guard, FOK, limit price and reduce-only", func(t *testing.T) {
		tApp := newLockAppWith(t, 3, farExpiry, closeGenesis)
		ctx := tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
		daveBid := clobtypes.Order{
			OrderId:      clobtypes.OrderId{SubaccountId: constants.Dave_Num0, ClientId: 61, ClobPairId: 0},
			Side:         clobtypes.Order_SIDE_BUY,
			Quantums:     300_000_000,
			Subticks:     50_000_000_000,
			GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
		}
		res := placeOrder(t, ctx, tApp, daveBid)
		require.True(t, res.IsOK(), res.Log)

		// A non-close taker that reaches the match guard (placed without
		// ante) does not fill.
		nonClose := aliceClose
		nonClose.OrderId.ClientId = 62
		nonClose.ReduceOnly = false
		nonCloseTx := signedTx(t, ctx, tApp.App, cosigned(clobtypes.NewMsgPlaceOrder(nonClose)))
		filled, _, err := tApp.App.ClobKeeper.PlaceShortTermOrder(ctx.WithTxBytes(nonCloseTx),
			clobtypes.NewMsgPlaceOrder(nonClose))
		require.Equal(t, satypes.BaseQuantums(0), filled)
		require.NotErrorIs(t, err, recoverylock.ErrLocked)
		require.Equal(t, big.NewInt(100_000_000), perpQuantums(ctx, tApp, constants.Alice_Num0))

		// Deprecated FOK: refused at top level and inside proposed operations.
		fok := aliceClose
		fok.OrderId.ClientId = 63
		fok.TimeInForce = clobtypes.Order_TIME_IN_FORCE_FILL_OR_KILL
		fokTx := signedTx(t, ctx, tApp.App, cosigned(clobtypes.NewMsgPlaceOrder(fok)))
		res = checkTx(tApp, fokTx)
		require.False(t, res.IsOK())
		require.NotEqual(t, recoverylock.ErrLocked.Codespace(), res.Codespace, res.Log)
		ops := testtx.MustGetTxBytes(&clobtypes.MsgProposedOperations{OperationsQueue: []clobtypes.OperationRaw{
			{Operation: &clobtypes.OperationRaw_ShortTermOrderPlacement{ShortTermOrderPlacement: fokTx}},
		}})
		var results []*abcitypes.ExecTxResult
		ctx, results = deliverOnly(t, tApp, 4, ops, constants.EmptyMsgAddPremiumVotesTxBytes)
		require.False(t, results[0].IsOK())
		require.Equal(t, big.NewInt(100_000_000), perpQuantums(committed(tApp), tApp, constants.Alice_Num0))

		// Limit price above the best bid: no fill.
		daveBid.OrderId.ClientId = 68
		res = placeOrder(t, ctx, tApp, daveBid)
		require.True(t, res.IsOK(), res.Log)
		high := aliceClose
		high.OrderId.ClientId = 64
		high.Subticks = 60_000_000_000
		res = checkTx(tApp, signedTx(t, ctx, tApp.App, cosigned(clobtypes.NewMsgPlaceOrder(high))))
		require.True(t, res.IsOK(), res.Log)
		ctx = tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{})
		require.Equal(t, big.NewInt(100_000_000), perpQuantums(committed(tApp), tApp, constants.Alice_Num0))

		// Reduce-only: a close larger than the position fills only the
		// position; a second close fills nothing.
		bigger := aliceClose
		bigger.OrderId.ClientId = 65
		bigger.Quantums = 200_000_000
		res = checkTx(tApp, signedTx(t, ctx, tApp.App, cosigned(clobtypes.NewMsgPlaceOrder(bigger))))
		require.True(t, res.IsOK(), res.Log)
		ctx = tApp.AdvanceToBlock(6, testapp.AdvanceToBlockOptions{})
		require.Equal(t, big.NewInt(0), perpQuantums(committed(tApp), tApp, constants.Alice_Num0))
		again := aliceClose
		again.OrderId.ClientId = 66
		res = checkTx(tApp, signedTx(t, ctx, tApp.App, cosigned(clobtypes.NewMsgPlaceOrder(again))))
		require.NotEqual(t, recoverylock.ErrLocked.Codespace(), res.Codespace, res.Log)
		tApp.AdvanceToBlock(7, testapp.AdvanceToBlockOptions{})
		require.Equal(t, big.NewInt(0), perpQuantums(committed(tApp), tApp, constants.Alice_Num0), "never flips")
	})

	t.Run("listed maker against a liquidation", func(t *testing.T) {
		genesis := func() types.GenesisDoc {
			g := clobGenesis()
			testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *satypes.GenesisState) {
				gs.Subaccounts = []satypes.Subaccount{constants.Alice_Num0_10_000USD,
					constants.Dave_Num0_1BTC_Long_49501USD_Short, constants.Carl_Num0_1BTC_Short_100000USD}
			})
			testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *perptypes.GenesisState) {
				gs.Perpetuals = []perptypes.Perpetual{constants.BtcUsd_20PercentInitial_10PercentMaintenance_OpenInterest1}
			})
			return g
		}
		tApp := newLockAppWith(t, 4, farExpiry, genesis)
		ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
		bid := constants.LongTermOrder_Dave_Num0_Id0_Clob0_Buy1BTC_Price50000_GTBT10
		bid.OrderId.SubaccountId = constants.Alice_Num0
		bid.Subticks = 50_000_000_000
		bid.Quantums = 10_000_000
		bid.GoodTilOneof = &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: 100}
		res := placeOrder(t, ctx, tApp, bid)
		require.True(t, res.IsOK(), res.Log)
		ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
		_, err := tApp.App.Server.LiquidateSubaccounts(ctx, &api.LiquidateSubaccountsRequest{
			LiquidatableSubaccountIds: []satypes.SubaccountId{constants.Dave_Num0}})
		require.NoError(t, err)
		tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{})
		require.Equal(t, big.NewInt(0), perpQuantums(committed(tApp), tApp, constants.Alice_Num0),
			"the listed maker is not filled by the liquidation")
	})

	t.Run("affiliate fee split unchanged", func(t *testing.T) {
		genesis := func() types.GenesisDoc {
			g := closeGenesis()
			testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *feetiertypes.GenesisState) {
				gs.Params = constants.PerpetualFeeParams
			})
			withAffiliateTiers(t, &g)
			return g
		}
		outcome := map[bool]string{}
		for _, active := range []bool{true, false} {
			activation := int64(4)
			if !active {
				activation = 1000
			}
			tApp := newLockAppWith(t, activation, farExpiry, genesis)
			ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
			res := checkTx(tApp, signedTx(t, ctx, tApp.App, alone(&affiliatestypes.MsgRegisterAffiliate{
				Referee: listed.String(), Affiliate: recovery.String()})))
			require.True(t, res.IsOK(), res.Log)
			ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})
			res = placeOrder(t, ctx, tApp, clobtypes.Order{
				OrderId:      clobtypes.OrderId{SubaccountId: constants.Dave_Num0, ClientId: 67, ClobPairId: 0},
				Side:         clobtypes.Order_SIDE_BUY,
				Quantums:     100_000_000,
				Subticks:     50_000_000_000,
				GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
			})
			require.True(t, res.IsOK(), res.Log)
			res = checkTx(tApp, signedTx(t, ctx, tApp.App, cosigned(clobtypes.NewMsgPlaceOrder(aliceClose))))
			require.True(t, res.IsOK(), res.Log)
			tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{})
			state := committed(tApp)
			var s string
			for _, id := range []satypes.SubaccountId{constants.Alice_Num0, constants.Dave_Num0,
				{Owner: recovery.String()}} {
				sub := tApp.App.SubaccountsKeeper.GetSubaccount(state, id)
				s += sub.String() + "\n"
			}
			require.Empty(t, tApp.App.SubaccountsKeeper.GetSubaccount(state, constants.Alice_Num0).PerpetualPositions)
			outcome[active] = s
		}
		require.Equal(t, outcome[false], outcome[true])
	})
}

// TestRecoveryLockClobProtocolSettlement: deleveraging at the bankruptcy price
// and final settlement at the oracle price against a listed offsetting
// subaccount run in the committed operations path exactly as without the
// lock; a wrong final settlement flag is refused.
func TestRecoveryLockClobProtocolSettlement(t *testing.T) {
	genesis := func(final bool) func() types.GenesisDoc {
		return func() types.GenesisDoc {
			// Negative TNC: deleveraging at the bankruptcy price. In a final
			// settlement market with non-negative TNC: at the oracle price.
			daveUsdc := big.NewInt(-50_001_000_000)
			if final {
				daveUsdc = big.NewInt(-49_000_000_000)
			}
			g := clobGenesis()
			testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *satypes.GenesisState) {
				gs.Subaccounts = []satypes.Subaccount{
					{
						Id:             &constants.Dave_Num0,
						AssetPositions: testutil.CreateUsdcAssetPositions(daveUsdc),
						PerpetualPositions: []*satypes.PerpetualPosition{testutil.CreateSinglePerpetualPosition(0,
							big.NewInt(100_000_000), big.NewInt(0), big.NewInt(0))},
					},
					{
						Id:             &constants.Alice_Num0,
						AssetPositions: testutil.CreateUsdcAssetPositions(big.NewInt(100_000_000_000)),
						PerpetualPositions: []*satypes.PerpetualPosition{testutil.CreateSinglePerpetualPosition(0,
							big.NewInt(-100_000_000), big.NewInt(0), big.NewInt(0))},
					},
				}
			})
			testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *perptypes.GenesisState) {
				gs.Perpetuals = []perptypes.Perpetual{constants.BtcUsd_20PercentInitial_10PercentMaintenance_OpenInterest1}
			})
			if final {
				testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *clobtypes.GenesisState) {
					p := constants.ClobPair_Btc
					p.Status = clobtypes.ClobPair_STATUS_FINAL_SETTLEMENT
					gs.ClobPairs = []clobtypes.ClobPair{p}
				})
			}
			return g
		}
	}
	for _, final := range []bool{false, true} {
		outcome := map[bool]string{}
		for _, active := range []bool{true, false} {
			activation := int64(2)
			if !active {
				activation = 1000
			}
			tApp := newLockAppWith(t, activation, farExpiry, genesis(final))
			tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
			deleverage := func(flag bool) []byte {
				return testtx.MustGetTxBytes(&clobtypes.MsgProposedOperations{OperationsQueue: []clobtypes.OperationRaw{
					clobtestutils.NewMatchOperationRawFromPerpetualDeleveragingLiquidation(clobtypes.MatchPerpetualDeleveraging{
						Liquidated:  constants.Dave_Num0,
						PerpetualId: 0,
						Fills: []clobtypes.MatchPerpetualDeleveraging_Fill{{
							OffsettingSubaccountId: constants.Alice_Num0, FillAmount: 100_000_000}},
						IsFinalSettlement: flag,
					}),
				}})
			}
			_, results := deliverOnly(t, tApp, 3, deleverage(!final), constants.EmptyMsgAddPremiumVotesTxBytes)
			require.False(t, results[0].IsOK(), "a wrong final settlement flag is refused")
			require.NotEqual(t, recoverylock.ErrLocked.Codespace(), results[0].Codespace, results[0].Log)
			_, results = deliverOnly(t, tApp, 4, deleverage(final), constants.EmptyMsgAddPremiumVotesTxBytes)
			require.True(t, results[0].IsOK(), results[0].Log)
			state := committed(tApp)
			alice := tApp.App.SubaccountsKeeper.GetSubaccount(state, constants.Alice_Num0)
			dave := tApp.App.SubaccountsKeeper.GetSubaccount(state, constants.Dave_Num0)
			require.Empty(t, alice.PerpetualPositions)
			require.Empty(t, dave.PerpetualPositions)
			outcome[active] = alice.String() + dave.String()
		}
		require.Equal(t, outcome[false], outcome[true], "final settlement %v", final)
	}
}

// TestRecoveryLockSendingCollateral: subaccount transfers out of a listed
// subaccount are refused standalone and bundled with an unlisted owner's
// order, in CheckTx, simulation and DeliverTx; an unlisted owner may fund a
// listed subaccount; withdrawals to the wallet or the recovery address pass
// co-signed and an unsafe recipient is refused; leverage updates stay
// refused for the listed owner and pass for an unlisted one; the installed
// sending wrapper refuses the vault's transfer out of a listed subaccount.
func TestRecoveryLockSendingCollateral(t *testing.T) {
	tApp := newLockApp(t, 2, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	usdcID := constants.Usdc.Id
	out := &sendingtypes.MsgCreateTransfer{Transfer: &sendingtypes.Transfer{Sender: constants.Alice_Num0,
		Recipient: constants.Dave_Num0, AssetId: usdcID, Amount: 1_000_000}}
	daveOrder := constants.LongTermOrder_Dave_Num0_Id0_Clob0_Buy1BTC_Price50000_GTBT10
	daveOrder.GoodTilOneof = &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: 100}
	refused := map[string]txOpts{
		"standalone transfer": cosigned(out),
		"bundled with an unlisted order": {msgs: []sdk.Msg{out, clobtypes.NewMsgPlaceOrder(daveOrder)},
			payer: feePayer, signers: []sdk.AccAddress{listed, attacker, feePayer}},
		"withdraw to an unsafe recipient": cosigned(&sendingtypes.MsgWithdrawFromSubaccount{
			Sender: constants.Alice_Num0, Recipient: attacker.String(), AssetId: usdcID, Quantums: 1}),
		"leverage": cosigned(&clobtypes.MsgUpdateLeverage{SubaccountId: &constants.Alice_Num0,
			ClobPairLeverage: []*clobtypes.LeverageEntry{{ClobPairId: 0, CustomImfPpm: 500_000}}}),
	}
	var txs [][]byte
	for _, name := range sortedKeys(refused) {
		tx := signedTx(t, ctx, tApp.App, refused[name])
		res := checkTx(tApp, tx)
		requireLocked(t, res.Codespace, res.Code, name+": "+res.Log)
		_, _, err := tApp.App.Simulate(tx)
		requireLockedErr(t, err)
		txs = append(txs, tx)
	}
	before := tApp.App.SubaccountsKeeper.GetSubaccount(committed(tApp), constants.Alice_Num0)
	ctx, results := deliverOnly(t, tApp, 3, txs...)
	for _, r := range results {
		requireLocked(t, r.Codespace, r.Code, r.Log)
	}
	require.Equal(t, before, tApp.App.SubaccountsKeeper.GetSubaccount(committed(tApp), constants.Alice_Num0))

	// Allowed: unlisted funding, withdrawals to self and recovery, unlisted
	// leverage.
	allowed := [][]byte{
		signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{&sendingtypes.MsgCreateTransfer{Transfer: &sendingtypes.Transfer{
			Sender: constants.Dave_Num0, Recipient: constants.Alice_Num0, AssetId: usdcID, Amount: 5_000_000}}},
			signers: []sdk.AccAddress{attacker}}),
		signedTx(t, ctx, tApp.App, cosigned(&sendingtypes.MsgWithdrawFromSubaccount{Sender: constants.Alice_Num0,
			Recipient: listed.String(), AssetId: usdcID, Quantums: 1_000_000})),
	}
	for _, tx := range allowed {
		_, _, err := tApp.App.Simulate(tx)
		require.NoError(t, err)
	}
	ctx, results = deliverOnly(t, tApp, 4, allowed...)
	for _, r := range results {
		require.True(t, r.IsOK(), r.Log)
	}
	after := tApp.App.SubaccountsKeeper.GetSubaccount(committed(tApp), constants.Alice_Num0)
	require.Equal(t, new(big.Int).Add(before.GetUsdcPosition(), big.NewInt(4_000_000)), after.GetUsdcPosition())
	recoveryWithdraw := signedTx(t, ctx, tApp.App, cosigned(&sendingtypes.MsgWithdrawFromSubaccount{
		Sender: constants.Alice_Num0, Recipient: recovery.String(), AssetId: usdcID, Quantums: 1_000_000}))
	daveLeverage := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{&clobtypes.MsgUpdateLeverage{
		SubaccountId: &constants.Dave_Num0, ClobPairLeverage: []*clobtypes.LeverageEntry{{ClobPairId: 0,
			CustomImfPpm: 500_000}}}}, signers: []sdk.AccAddress{attacker}})
	res := checkTx(tApp, daveLeverage)
	require.True(t, res.IsOK(), res.Log)
	_, results = deliverOnly(t, tApp, 5, recoveryWithdraw, daveLeverage)
	for _, r := range results {
		require.True(t, r.IsOK(), r.Log)
	}

	// The vault's transfer out of a listed subaccount, through the installed
	// sending wrapper.
	cached, _ := committed(tApp).WithBlockHeight(6).CacheContext()
	subaccounts := tApp.App.SubaccountsKeeper
	sourceBefore := subaccounts.GetSubaccount(cached, constants.Alice_Num0)
	recipientBefore := subaccounts.GetSubaccount(cached, constants.Dave_Num0)
	bankBefore := tApp.App.BankKeeper.GetAllBalances(cached, attacker)
	require.ErrorIs(t, subaccounts.TransferFundsFromSubaccountToSubaccount(
		cached, constants.Alice_Num0, constants.Dave_Num0, usdcID, big.NewInt(1_000_000),
	), recoverylock.ErrLocked)
	require.Equal(t, sourceBefore, subaccounts.GetSubaccount(cached, constants.Alice_Num0))
	require.Equal(t, recipientBefore, subaccounts.GetSubaccount(cached, constants.Dave_Num0))
	require.ErrorIs(t, subaccounts.WithdrawFundsFromSubaccountToAccount(
		cached, constants.Alice_Num0, attacker, usdcID, big.NewInt(1_000_000),
	), recoverylock.ErrLocked)
	require.Equal(t, sourceBefore, subaccounts.GetSubaccount(cached, constants.Alice_Num0))
	require.Equal(t, bankBefore, tApp.App.BankKeeper.GetAllBalances(cached, attacker))

	_, err := tApp.App.VaultKeeper.DepositToMegavault(cached, constants.Alice_Num0, big.NewInt(1_000_000))
	require.ErrorIs(t, err, recoverylock.ErrLocked)
}

// TestRecoveryLockAuthenticatorSelection: a co-signed close that selects a
// smart account authenticator is refused in CheckTx, Recheck (admitted
// before activation), simulation and inside proposed operations; the fee
// payer must sign and declare a non-zero fee, no fee is deducted on the
// clob branch, and a fee grant is refused. An unlisted account's ordinary
// transaction that selects its authenticator passes in simulation, CheckTx
// and Recheck.
func TestRecoveryLockAuthenticatorSelection(t *testing.T) {
	const activation = 4
	tApp := newLockAppWith(t, activation, farExpiry, closeGenesis)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	for _, a := range []sdk.AccAddress{listed, attacker} {
		res := checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{&accountplustypes.MsgAddAuthenticator{
			Sender: a.String(), AuthenticatorType: "SignatureVerification", Data: privKey(a).PubKey().Bytes()}},
			signers: []sdk.AccAddress{a}}))
		require.True(t, res.IsOK(), res.Log)
	}
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
	ext := func(id uint64) txOpts {
		o := cosigned(clobtypes.NewMsgPlaceOrder(aliceClose))
		o.ext = mustAny(t, &accountplustypes.TxExtension{SelectedAuthenticators: []uint64{id}})
		return o
	}
	ids, err := tApp.App.AccountPlusKeeper.GetAuthenticatorDataForAccount(ctx, listed)
	require.NoError(t, err)
	require.NotEmpty(t, ids)
	daveIDs, err := tApp.App.AccountPlusKeeper.GetAuthenticatorDataForAccount(ctx, attacker)
	require.NoError(t, err)
	require.NotEmpty(t, daveIDs)
	daveExt := txOpts{msgs: []sdk.Msg{&sendingtypes.MsgDepositToSubaccount{Sender: attacker.String(),
		Recipient: constants.Dave_Num0, AssetId: constants.Usdc.Id, Quantums: 1}}, signers: []sdk.AccAddress{attacker},
		ext: mustAny(t, &accountplustypes.TxExtension{SelectedAuthenticators: []uint64{daveIDs[0].Id}})}
	admitted := signedTx(t, ctx, tApp.App, ext(ids[0].Id))
	admit(tApp, admitted)
	daveAdmitted := signedTx(t, ctx, tApp.App, daveExt)
	adm := admit(tApp, daveAdmitted)
	require.True(t, adm.IsOK(), adm.Log)
	ctx = tApp.AdvanceToBlock(activation, testapp.AdvanceToBlockOptions{})

	rec := recheck(tApp, admitted)
	requireLocked(t, rec.Codespace, rec.Code, rec.Log)
	selected := signedTx(t, ctx, tApp.App, ext(ids[0].Id))
	res := checkTx(tApp, selected)
	requireLocked(t, res.Codespace, res.Code, res.Log)
	_, _, err = tApp.App.Simulate(selected)
	requireLockedErr(t, err)
	zeroFee := cosigned(clobtypes.NewMsgPlaceOrder(aliceClose))
	zeroFee.fee = sdk.Coins{}
	granted := cosigned(clobtypes.NewMsgPlaceOrder(aliceClose))
	granted.granter = attacker
	for _, o := range []txOpts{zeroFee, granted, alone(clobtypes.NewMsgPlaceOrder(aliceClose))} {
		res = checkTx(tApp, signedTx(t, ctx, tApp.App, o))
		require.False(t, res.IsOK())
	}
	ops := testtx.MustGetTxBytes(&clobtypes.MsgProposedOperations{OperationsQueue: []clobtypes.OperationRaw{
		{Operation: &clobtypes.OperationRaw_ShortTermOrderPlacement{ShortTermOrderPlacement: selected}},
	}})
	var results []*abcitypes.ExecTxResult
	ctx, results = deliverOnly(t, tApp, activation+1, ops, constants.EmptyMsgAddPremiumVotesTxBytes)
	require.False(t, results[0].IsOK())
	require.Contains(t, results[0].Log, recoverylock.ErrLocked.Error())

	// The unlisted control passes in every mode.
	rec = recheck(tApp, daveAdmitted)
	require.True(t, rec.IsOK(), rec.Log)
	fresh := signedTx(t, ctx, tApp.App, daveExt)
	_, _, err = tApp.App.Simulate(fresh)
	require.NoError(t, err)

	// A co-signed close without authenticators executes and the fee payer
	// pays no fee on the clob branch.
	res = placeOrder(t, ctx, tApp, clobtypes.Order{
		OrderId:      clobtypes.OrderId{SubaccountId: constants.Dave_Num0, ClientId: 70, ClobPairId: 0},
		Side:         clobtypes.Order_SIDE_BUY,
		Quantums:     100_000_000,
		Subticks:     50_000_000_000,
		GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
	})
	require.True(t, res.IsOK(), res.Log)
	payerBefore := tApp.App.BankKeeper.GetAllBalances(committed(tApp), feePayer)
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, cosigned(clobtypes.NewMsgPlaceOrder(aliceClose))))
	require.True(t, res.IsOK(), res.Log)
	tApp.AdvanceToBlock(activation+2, testapp.AdvanceToBlockOptions{})
	require.Equal(t, big.NewInt(0), perpQuantums(committed(tApp), tApp, constants.Alice_Num0))
	require.Equal(t, payerBefore, tApp.App.BankKeeper.GetAllBalances(committed(tApp), feePayer))
}

// TestRecoveryLockVaultLifecycle: with the lock active, an unlisted deposit
// into the megavault through the installed sending wrapper mints shares; a
// listed owner's scheduled share unlock completes (it moves no funds); the
// governance authority allocates to and retrieves from a vault out of the
// megavault's own subaccount.
func TestRecoveryLockVaultLifecycle(t *testing.T) {
	genesis := func() types.GenesisDoc {
		g := clobGenesis()
		testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *satypes.GenesisState) {
			gs.Subaccounts = append(gs.Subaccounts, satypes.Subaccount{
				Id:             &vaulttypes.MegavaultMainSubaccount,
				AssetPositions: testutil.CreateUsdcAssetPositions(big.NewInt(1_000_000_000)),
			})
		})
		testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *vaulttypes.GenesisState) {
			gs.TotalShares = vaulttypes.NumShares{NumShares: dtypes.NewIntFromUint64(1_000)}
			gs.OwnerShares = []vaulttypes.OwnerShare{{Owner: listed.String(),
				Shares: vaulttypes.NumShares{NumShares: dtypes.NewIntFromUint64(1_000)}}}
			gs.AllOwnerShareUnlocks = []vaulttypes.OwnerShareUnlocks{{OwnerAddress: listed.String(),
				ShareUnlocks: []vaulttypes.ShareUnlock{{Shares: vaulttypes.NumShares{
					NumShares: dtypes.NewIntFromUint64(500)}, UnlockBlockHeight: 4}}}}
			gs.Vaults = []vaulttypes.Vault{{VaultId: constants.Vault_Clob0, VaultParams: constants.VaultParams}}
		})
		testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *delaymsgtypes.GenesisState) {
			unlock, err := codectypes.NewAnyWithValue(&vaulttypes.MsgUnlockShares{
				Authority: delaymsgtypes.ModuleAddress.String(), OwnerAddress: listed.String()})
			require.NoError(t, err)
			gs.DelayedMessages = []*delaymsgtypes.DelayedMessage{{Id: 0, Msg: unlock, BlockHeight: 4}}
			gs.NextDelayedMessageId = 1
		})
		return g
	}
	tApp := newLockAppWith(t, 2, farExpiry, genesis)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	_, found := tApp.App.VaultKeeper.GetOwnerShareUnlocks(ctx, listed.String())
	require.True(t, found)

	c, _ := ctx.CacheContext()
	vault := tApp.App.VaultKeeper
	sharesBefore, found := vault.GetOwnerShares(c, listed.String())
	require.True(t, found)
	totalBefore := vault.GetTotalShares(c)
	collateralBefore := tApp.App.SubaccountsKeeper.GetSubaccount(c, constants.Alice_Num0)
	_, err := vault.DepositToMegavault(c, constants.Alice_Num0, big.NewInt(1_000_000))
	require.ErrorIs(t, err, recoverylock.ErrLocked)
	sharesAfter, found := vault.GetOwnerShares(c, listed.String())
	require.True(t, found)
	require.Equal(t, sharesBefore, sharesAfter)
	require.Equal(t, totalBefore, vault.GetTotalShares(c))
	require.Equal(t, collateralBefore, tApp.App.SubaccountsKeeper.GetSubaccount(c, constants.Alice_Num0))

	deposit := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{&vaulttypes.MsgDepositToMegavault{
		SubaccountId: &constants.Dave_Num0, QuoteQuantums: dtypes.NewInt(1_000_000)}}, signers: []sdk.AccAddress{attacker}})
	_, _, err = tApp.App.Simulate(deposit)
	require.NoError(t, err)
	_, results := deliverOnly(t, tApp, 3, deposit)
	require.True(t, results[0].IsOK(), results[0].Log)
	shares, found := tApp.App.VaultKeeper.GetOwnerShares(committed(tApp), attacker.String())
	require.True(t, found && shares.NumShares.BigInt().Sign() > 0)

	tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{})
	_, found = tApp.App.VaultKeeper.GetOwnerShareUnlocks(committed(tApp), listed.String())
	require.False(t, found, "the scheduled unlock completed")

	router := tApp.App.MsgServiceRouter()
	gov := lib.GovModuleAddress.String()
	cached, _ := committed(tApp).WithBlockHeight(6).CacheContext()
	for _, msg := range []sdk.Msg{
		&vaulttypes.MsgAllocateToVault{Authority: gov, VaultId: constants.Vault_Clob0,
			QuoteQuantums: dtypes.NewInt(100_000_000)},
		&vaulttypes.MsgRetrieveFromVault{Authority: gov, VaultId: constants.Vault_Clob0,
			QuoteQuantums: dtypes.NewInt(50_000_000)},
	} {
		_, err := router.Handler(msg)(cached, msg)
		require.NoError(t, err, sdk.MsgTypeURL(msg))
	}
	vaultSub := tApp.App.SubaccountsKeeper.GetSubaccount(cached, *constants.Vault_Clob0.ToSubaccountId())
	require.Equal(t, big.NewInt(50_000_000), vaultSub.GetUsdcPosition())
}

func TestRecoveryLockTWAPChildFill(t *testing.T) {
	const activation = 4
	tApp := newLockAppWith(t, activation, farExpiry, clobGenesis)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	ctx, _ = ctx.CacheContext()
	clob := tApp.App.ClobKeeper
	subaccounts := tApp.App.SubaccountsKeeper
	parents := []clobtypes.Order{aliceRestingBuy, aliceRestingBuy}
	parents[1].OrderId.SubaccountId = constants.Bob_Num0
	for i, parent := range parents {
		parent.OrderId.ClientId = uint32(200 + i)
		parent.OrderId.OrderFlags = clobtypes.OrderIdFlags_Twap
		parent.Quantums = 50_000_000
		parent.Subticks = aliceClose.Subticks
		parent.TwapParameters = &clobtypes.TwapParameters{Duration: 60, Interval: 30}
		parent.GoodTilOneof = &clobtypes.Order_GoodTilBlockTime{
			GoodTilBlockTime: uint32(ctx.BlockTime().Unix() + 120),
		}
		clob.SetTWAPOrderPlacement(ctx, parent, uint32(ctx.BlockHeight()))
		parents[i] = parent
	}

	ctx = ctx.WithIsCheckTx(false).WithBlockHeight(activation).WithBlockTime(ctx.BlockTime().Add(time.Second))
	clob.GenerateAndPlaceTriggeredTwapSuborders(ctx)
	taker := aliceClose
	taker.OrderId.SubaccountId = constants.Dave_Num0
	taker.ReduceOnly = false
	for i, parent := range parents {
		id := parent.OrderId
		id.OrderFlags = clobtypes.OrderIdFlags_TwapSuborder
		placement, found := clob.GetLongTermOrderPlacement(ctx, id)
		require.True(t, found)
		maker := placement.Order
		before := subaccounts.GetSubaccount(ctx, id.SubaccountId)
		takerBefore := subaccounts.GetSubaccount(ctx, taker.OrderId.SubaccountId)
		match := clobtypes.MatchWithOrders{MakerOrder: &maker, TakerOrder: &taker, FillAmount: 10_000_000}
		success, _, makerResult, _, err := clob.ProcessSingleMatch(ctx, &match, nil, affiliatestypes.AffiliateParameters{})
		if i == 0 {
			require.ErrorIs(t, err, satypes.ErrFailedToUpdateSubaccounts)
			require.Contains(t, err.Error(), "order is locked")
			require.Equal(t, satypes.NewlyUndercollateralized, makerResult)
			require.False(t, success)
			require.Equal(t, before, subaccounts.GetSubaccount(ctx, id.SubaccountId))
			require.Equal(t, takerBefore, subaccounts.GetSubaccount(ctx, taker.OrderId.SubaccountId))
		} else {
			require.NoError(t, err)
			require.True(t, success)
			require.NotEqual(t, before, subaccounts.GetSubaccount(ctx, id.SubaccountId))
		}
	}
}

func TestRecoveryLockVaultQuoteFill(t *testing.T) {
	vaultID := constants.Vault_Clob0
	vaultSubaccount := vaultID.ToSubaccountId()
	for _, name := range []string{"listed", "unlisted"} {
		t.Run(name, func(t *testing.T) {
			genesis := func() types.GenesisDoc {
				g := clobGenesis()
				testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *satypes.GenesisState) {
					gs.Subaccounts = append(gs.Subaccounts, satypes.Subaccount{
						Id: vaultSubaccount, AssetPositions: testutil.CreateUsdcAssetPositions(big.NewInt(10_000_000_000)),
					})
				})
				return g
			}
			var extra []string
			if name == "listed" {
				extra = append(extra, vaultSubaccount.Owner)
			}
			tApp := newLockAppWith(t, 3, farExpiry, genesis, extra...)
			ctx := tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
			ctx, _ = ctx.WithIsCheckTx(false).CacheContext()
			vault := tApp.App.VaultKeeper
			require.NoError(t, vault.SetVaultParams(ctx, vaultID, constants.VaultParams))
			quotes, err := vault.GetVaultClobOrders(ctx, vaultID)
			require.NoError(t, err)
			require.NotEmpty(t, quotes)
			quote := quotes[0]
			require.Equal(t, *vaultSubaccount, quote.OrderId.SubaccountId)
			require.Equal(t, clobtypes.Order_SIDE_SELL, quote.Side)
			require.NoError(t, vault.PlaceVaultClobOrder(ctx, vaultID, quote))
			taker := aliceClose
			taker.OrderId.SubaccountId = constants.Dave_Num0
			taker.ReduceOnly = false
			taker.Side = clobtypes.Order_SIDE_BUY
			taker.Subticks = quote.Subticks
			subaccounts := tApp.App.SubaccountsKeeper
			before := subaccounts.GetSubaccount(ctx, *vaultSubaccount)
			takerBefore := subaccounts.GetSubaccount(ctx, taker.OrderId.SubaccountId)
			match := clobtypes.MatchWithOrders{
				MakerOrder: quote, TakerOrder: &taker, FillAmount: satypes.BaseQuantums(quote.Quantums),
			}
			success, _, makerResult, _, err := tApp.App.ClobKeeper.ProcessSingleMatch(
				ctx, &match, nil, affiliatestypes.AffiliateParameters{},
			)
			if name == "listed" {
				require.ErrorIs(t, err, satypes.ErrFailedToUpdateSubaccounts)
				require.Contains(t, err.Error(), "order is locked")
				require.Equal(t, satypes.NewlyUndercollateralized, makerResult)
				require.False(t, success)
				require.Equal(t, before, subaccounts.GetSubaccount(ctx, *vaultSubaccount))
				require.Equal(t, takerBefore, subaccounts.GetSubaccount(ctx, taker.OrderId.SubaccountId))
			} else {
				require.NoError(t, err)
				require.True(t, success)
				require.NotEqual(t, before, subaccounts.GetSubaccount(ctx, *vaultSubaccount))
			}
		})
	}
}

func TestRecoveryLockFundingSettlement(t *testing.T) {
	genesis := func() types.GenesisDoc {
		g := closeGenesis()
		testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *perptypes.GenesisState) {
			gs.Perpetuals[0].Params.DefaultFundingPpm = 100
		})
		testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *epochstypes.GenesisState) {
			for i := range gs.EpochInfoList {
				if gs.EpochInfoList[i].Name == string(epochstypes.FundingTickEpochInfoName) {
					gs.EpochInfoList[i].Duration = 60
				}
			}
		})
		return g
	}
	tApp := newLockAppWith(t, 3, farExpiry, genesis)
	tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
	state := committed(tApp)
	perpetuals := tApp.App.PerpetualsKeeper
	before, err := perpetuals.GetPerpetual(state, 0)
	require.NoError(t, err)
	next := tApp.App.EpochsKeeper.MustGetFundingTickEpochInfo(state).NextTick
	ctx := tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{BlockTime: time.Unix(int64(next), 0)})
	after, err := perpetuals.GetPerpetual(committed(tApp), 0)
	require.NoError(t, err)
	require.Positive(t, after.FundingIndex.BigInt().Cmp(before.FundingIndex.BigInt()))

	subaccounts := tApp.App.SubaccountsKeeper
	listedPosition := subaccounts.GetSubaccount(committed(tApp), constants.Alice_Num0)
	require.Len(t, listedPosition.PerpetualPositions, 1)
	indexDelta := new(big.Int).Sub(after.FundingIndex.BigInt(), listedPosition.PerpetualPositions[0].FundingIndex.BigInt())
	payment := new(big.Int).Mul(indexDelta, big.NewInt(100))
	require.Positive(t, payment.Sign())
	want := new(big.Int).Sub(big.NewInt(60_000_000_000), payment)
	require.True(t, want.IsUint64())

	maker := aliceClose
	maker.OrderId.SubaccountId = constants.Dave_Num0
	maker.OrderId.ClientId = 250
	maker.Side = clobtypes.Order_SIDE_BUY
	maker.ReduceOnly = false
	maker.TimeInForce = clobtypes.Order_TIME_IN_FORCE_UNSPECIFIED
	res := placeOrder(t, ctx, tApp, maker)
	require.True(t, res.IsOK(), res.Log)

	open := aliceClose
	open.ReduceOnly = false
	cached, _ := committed(tApp).WithBlockHeight(4).WithBlockTime(ctx.BlockTime()).CacheContext()
	beforeRefusal := subaccounts.GetSubaccount(cached, constants.Alice_Num0)
	match := clobtypes.MatchWithOrders{MakerOrder: &maker, TakerOrder: &open, FillAmount: 100_000_000}
	_, _, _, _, err = tApp.App.ClobKeeper.ProcessSingleMatch(cached, &match, nil, affiliatestypes.AffiliateParameters{})
	require.ErrorIs(t, err, satypes.ErrFailedToUpdateSubaccounts)
	require.Contains(t, err.Error(), "order is locked")
	require.Equal(t, beforeRefusal, subaccounts.GetSubaccount(cached, constants.Alice_Num0))
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, cosigned(clobtypes.NewMsgPlaceOrder(open))))
	requireLocked(t, res.Codespace, res.Code, res.Log)
	require.Equal(t, listedPosition, subaccounts.GetSubaccount(committed(tApp), constants.Alice_Num0))

	res = checkTx(tApp, signedTx(t, ctx, tApp.App, cosigned(clobtypes.NewMsgPlaceOrder(aliceClose))))
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{})
	settled := subaccounts.GetSubaccount(ctx, constants.Alice_Num0)
	require.Empty(t, settled.PerpetualPositions)
	require.Equal(t, want, settled.GetUsdcPosition())

	asset := constants.Usdc
	bank := tApp.App.BankKeeper
	recoveryBefore := bank.GetBalance(ctx, recovery, asset.Denom)
	withdraw := &sendingtypes.MsgWithdrawFromSubaccount{
		Sender: constants.Alice_Num0, Recipient: recovery.String(), AssetId: asset.Id, Quantums: want.Uint64(),
	}
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, cosigned(withdraw)))
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(6, testapp.AdvanceToBlockOptions{})
	require.Equal(
		t, recoveryBefore.Add(sdk.NewInt64Coin(asset.Denom, want.Int64())), bank.GetBalance(ctx, recovery, asset.Denom),
	)
	final := subaccounts.GetSubaccount(ctx, constants.Alice_Num0)
	require.Zero(t, final.GetUsdcPosition().Sign())
}
