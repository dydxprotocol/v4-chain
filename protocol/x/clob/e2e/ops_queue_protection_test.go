package clob_test

import (
	"context"
	"math/big"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	abcitypes "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/dydxprotocol/v4-chain/protocol/daemons/liquidation/api"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	clobtest "github.com/dydxprotocol/v4-chain/protocol/testutil/clob"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	testutil "github.com/dydxprotocol/v4-chain/protocol/testutil/util"
	assettypes "github.com/dydxprotocol/v4-chain/protocol/x/assets/types"
	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	feetiertypes "github.com/dydxprotocol/v4-chain/protocol/x/feetiers/types"
	perptypes "github.com/dydxprotocol/v4-chain/protocol/x/perpetuals/types"
	pricestypes "github.com/dydxprotocol/v4-chain/protocol/x/prices/types"
	sendingtypes "github.com/dydxprotocol/v4-chain/protocol/x/sending/types"
	satypes "github.com/dydxprotocol/v4-chain/protocol/x/subaccounts/types"
	"github.com/stretchr/testify/require"
)

func TestE2E_DeferredSubaccountStateIsolatesCheckStateAndPreservesStatefulTracking(t *testing.T) {
	alice0 := constants.Alice_Num0
	alice1 := constants.Alice_Num1
	alice2 := satypes.SubaccountId{Owner: constants.Alice_Num0.Owner, Number: 2}
	bob0 := constants.Bob_Num0

	const (
		alice0Usdc = int64(50_000_000_000) // $50,000
		alice1Usdc = int64(25_000_000)     // $25 (passes $20 short-term floor, too small for 1 BTC)
		bob0Usdc   = int64(50_000_000_000) // $50,000
	)

	tApp := testapp.NewTestAppBuilder(t).
		WithNonDeterminismChecksEnabled(false).
		WithGenesisDocFn(func() (genesis cmttypes.GenesisDoc) {
			genesis = testapp.DefaultGenesis()
			testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(state *perptypes.GenesisState) {
				state.LiquidityTiers = []perptypes.LiquidityTier{
					{
						Id:                     constants.BtcUsd_20PercentInitial_10PercentMaintenance.Params.LiquidityTier,
						Name:                   "Test-20pct",
						InitialMarginPpm:       200_000,
						MaintenanceFractionPpm: 500_000,
						ImpactNotional:         1_000_000_000,
					},
				}
				state.Perpetuals = []perptypes.Perpetual{constants.BtcUsd_20PercentInitial_10PercentMaintenance}
			})
			testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(state *satypes.GenesisState) {
				state.Subaccounts = []satypes.Subaccount{
					{Id: &alice0, AssetPositions: testutil.CreateUsdcAssetPositions(big.NewInt(alice0Usdc))},
					{Id: &alice1, AssetPositions: testutil.CreateUsdcAssetPositions(big.NewInt(alice1Usdc))},
					{Id: &bob0, AssetPositions: testutil.CreateUsdcAssetPositions(big.NewInt(bob0Usdc))},
				}
			})
			testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(state *banktypes.GenesisState) {
				for i := range state.Balances {
					if state.Balances[i].Address == satypes.ModuleAddress.String() {
						state.Balances[i].Coins = sdk.NewCoins(sdk.NewCoin(
							constants.Usdc.Denom,
							sdkmath.NewInt(alice0Usdc+alice1Usdc+bob0Usdc),
						))
					}
				}
			})
			testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(state *clobtypes.GenesisState) {
				state.ClobPairs = []clobtypes.ClobPair{constants.ClobPair_Btc}
			})
			testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(state *feetiertypes.GenesisState) {
				state.Params = feetiertypes.StandardParams()
			})
			return genesis
		}).Build()

	ctx := tApp.InitChain()
	ctx = tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{
		BlockTime: ctx.BlockTime().Add(time.Second),
	})

	// 1. Bob rests a short-term ask for 1 BTC @ $50,000.
	bobAsk := clobtypes.Order{
		OrderId: clobtypes.OrderId{
			SubaccountId: bob0,
			ClientId:     1,
			OrderFlags:   clobtypes.OrderIdFlags_ShortTerm,
			ClobPairId:   constants.ClobPair_Btc.Id,
		},
		Side:         clobtypes.Order_SIDE_SELL,
		Quantums:     10_000_000_000, // 1 BTC
		Subticks:     5_000_000_000,  // $50,000
		GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
	}
	bobAskTx := testapp.MustMakeCheckTx(ctx, tApp.App, testapp.MustMakeCheckTxOptions{
		AccAddressForSigning: bob0.Owner,
	}, clobtypes.NewMsgPlaceOrder(bobAsk))
	require.True(t, tApp.CheckTx(bobAskTx).IsOK())

	// 2. Alice submits [MsgCreateTransfer(alice0 -> alice1, $20k), MsgUpdateLeverage(alice1)].
	// Before the fix, ProcessTransfer mutated checkState so alice1 appeared to have $20k.
	aliceSeq := tApp.App.AccountKeeper.GetAccount(ctx, sdk.MustAccAddressFromBech32(alice0.Owner)).GetSequence()
	transferAndLevTx := testapp.MustMakeCheckTx(ctx, tApp.App, testapp.MustMakeCheckTxOptions{
		AccAddressForSigning:        alice0.Owner,
		AccSequenceNumberForSigning: aliceSeq,
	},
		sendingtypes.NewMsgCreateTransfer(&sendingtypes.Transfer{
			Sender:    alice0,
			Recipient: alice1,
			AssetId:   assettypes.AssetUsdc.Id,
			Amount:    20_000_000_000, // $20,000
		}),
		&clobtypes.MsgUpdateLeverage{
			SubaccountId: &alice1,
			ClobPairLeverage: []*clobtypes.LeverageEntry{{
				ClobPairId:   constants.ClobPair_Btc.Id,
				CustomImfPpm: 200_000,
			}},
		},
	)
	res := tApp.CheckTx(transferAndLevTx)
	require.True(t, res.IsOK(), "transferAndLevTx failed: code=%d log=%s", res.Code, res.Log)

	// 3. In the same block, alice1 tries to sweep Bob's 1 BTC ask ($10k IMR required).
	// Because the transfer did NOT leak into checkState, alice1 sees only $25 committed collateral
	// and cannot match, so MsgProposedOperations does NOT get poisoned with a NewlyUndercollateralized match.
	aliceSweep := clobtypes.Order{
		OrderId: clobtypes.OrderId{
			SubaccountId: alice1,
			ClientId:     2,
			OrderFlags:   clobtypes.OrderIdFlags_ShortTerm,
			ClobPairId:   constants.ClobPair_Btc.Id,
		},
		Side:         clobtypes.Order_SIDE_BUY,
		Quantums:     10_000_000_000, // 1 BTC
		Subticks:     5_000_000_000,
		GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
	}
	aliceSweepTx := testapp.MustMakeCheckTx(ctx, tApp.App, testapp.MustMakeCheckTxOptions{
		AccAddressForSigning: alice0.Owner,
	}, clobtypes.NewMsgPlaceOrder(aliceSweep))
	require.True(t, tApp.CheckTx(aliceSweepTx).IsOK())

	// 4. Also verify M1: [MsgCreateTransfer(alice0 -> alice2, $20k), MsgPlaceOrder(stateful on alice2)]
	// validates against the post-transfer balance, increments alice's sequence to aliceSeq+1 -> aliceSeq+2,
	// AND persists the uncommitted stateful order to the transient store so a same-block cancel succeeds.
	statefulOrder := clobtypes.Order{
		OrderId: clobtypes.OrderId{
			SubaccountId: alice2,
			ClientId:     3,
			OrderFlags:   clobtypes.OrderIdFlags_LongTerm,
			ClobPairId:   constants.ClobPair_Btc.Id,
		},
		Side:         clobtypes.Order_SIDE_BUY,
		Quantums:     10_000_000_000,
		Subticks:     4_000_000_000,
		GoodTilOneof: &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: uint32(ctx.BlockTime().Add(time.Hour).Unix())},
	}
	transferAndStatefulTx := testapp.MustMakeCheckTx(ctx, tApp.App, testapp.MustMakeCheckTxOptions{
		AccAddressForSigning:        alice0.Owner,
		AccSequenceNumberForSigning: aliceSeq + 1,
	},
		sendingtypes.NewMsgCreateTransfer(&sendingtypes.Transfer{
			Sender:    alice0,
			Recipient: alice2,
			AssetId:   assettypes.AssetUsdc.Id,
			Amount:    20_000_000_000,
		}),
		clobtypes.NewMsgPlaceOrder(statefulOrder),
	)
	require.True(t, tApp.CheckTx(transferAndStatefulTx).IsOK())

	// Same-block stateful cancel must find the uncommitted stateful order on alice2.
	cancelStatefulTx := testapp.MustMakeCheckTx(ctx, tApp.App, testapp.MustMakeCheckTxOptions{
		AccAddressForSigning:        alice0.Owner,
		AccSequenceNumberForSigning: aliceSeq + 2,
	}, clobtypes.NewMsgCancelOrderStateful(
		statefulOrder.OrderId,
		uint32(ctx.BlockTime().Add(time.Hour).Unix()),
	))
	require.True(t, tApp.CheckTx(cancelStatefulTx).IsOK())

	// 5. Commit block 3: MsgProposedOperations (tx 0) must succeed (Code == 0), NOT revert.
	tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{
		BlockTime: ctx.BlockTime().Add(time.Second),
		ValidateFinalizeBlock: func(
			_ sdk.Context,
			_ abcitypes.RequestFinalizeBlock,
			resp abcitypes.ResponseFinalizeBlock,
		) bool {
			require.NotEmpty(t, resp.TxResults)
			require.Equal(
				t,
				uint32(0),
				resp.TxResults[0].Code,
				"MsgProposedOperations unexpectedly failed: %s",
				resp.TxResults[0].Log,
			)
			return false
		},
	})
}

func TestE2E_ZeroFillGateAndLongTermOrderSurviveOverBudgetOpsQueue(t *testing.T) {
	// Carl holds a negative-TNC BTC short that cannot be deleveraged against Dave (same side / no overlap),
	// so GateWithdrawalsIfNegativeTncSubaccountSeen must emit the zero-fill sentinel at index 0.
	subaccounts := []satypes.Subaccount{
		constants.Carl_Num0_1BTC_Short_49999USD,
		constants.Dave_Num0_1BTC_Long_50000USD_Short,
		constants.Dave_Num1_10_000USD,
		constants.Alice_Num0_10_000USD,
	}

	tApp := testapp.NewTestAppBuilder(t).
		WithNonDeterminismChecksEnabled(false).
		WithGenesisDocFn(func() (genesis cmttypes.GenesisDoc) {
			genesis = testapp.DefaultGenesis()
			testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(state *perptypes.GenesisState) {
				state.Perpetuals = []perptypes.Perpetual{
					constants.BtcUsd_20PercentInitial_10PercentMaintenance_OpenInterest1,
				}
			})
			testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(state *satypes.GenesisState) {
				state.Subaccounts = subaccounts
			})
			testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(state *pricestypes.GenesisState) {
				*state = constants.TestPricesGenesisState
				pricesCopy := make([]pricestypes.MarketPrice, len(state.MarketPrices))
				copy(pricesCopy, state.MarketPrices)
				pricesCopy[constants.BtcUsd.MarketId] = pricestypes.MarketPrice{
					Id:       constants.BtcUsd.MarketId,
					Exponent: constants.TestMarketIdsToExponents[constants.BtcUsd.MarketId],
					Price:    5_050_000_000, // $50,500 so Carl's 1 BTC short ($49,999) has -$501 NC
				}
				state.MarketPrices = pricesCopy
			})
			testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(state *clobtypes.GenesisState) {
				state.ClobPairs = []clobtypes.ClobPair{constants.ClobPair_Btc}
			})
			return genesis
		}).Build()

	ctx := tApp.InitChain()
	ctx = tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{
		BlockTime: ctx.BlockTime().Add(time.Second),
	})

	// Place a committed long-term maker order for Alice so we verify it stays on the book across blocks.
	aliceLongTerm := clobtypes.Order{
		OrderId: clobtypes.OrderId{
			SubaccountId: constants.Alice_Num0,
			ClientId:     42,
			OrderFlags:   clobtypes.OrderIdFlags_LongTerm,
			ClobPairId:   constants.ClobPair_Btc.Id,
		},
		Side:         clobtypes.Order_SIDE_BUY,
		Quantums:     100_000_000, // 0.01 BTC
		Subticks:     4_000_000_000,
		GoodTilOneof: &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: uint32(ctx.BlockTime().Add(time.Hour).Unix())},
	}
	aliceAddr := sdk.MustAccAddressFromBech32(constants.Alice_Num0.Owner)
	aliceSeq := tApp.App.AccountKeeper.GetAccount(ctx, aliceAddr).GetSequence()
	ltTx := testapp.MustMakeCheckTx(ctx, tApp.App, testapp.MustMakeCheckTxOptions{
		AccAddressForSigning:        constants.Alice_Num0.Owner,
		AccSequenceNumberForSigning: aliceSeq,
	}, clobtypes.NewMsgPlaceOrder(aliceLongTerm))
	require.True(t, tApp.CheckTx(ltTx).IsOK())

	// Advance to block 3 so Alice's long-term order commits onto MemClob.
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{
		BlockTime: ctx.BlockTime().Add(time.Second),
	})

	// Report Carl as liquidatable and negative TNC via the liquidation daemon.
	_, err := tApp.App.Server.LiquidateSubaccounts(context.Background(), &api.LiquidateSubaccountsRequest{
		BlockHeight:                3,
		LiquidatableSubaccountIds:  []satypes.SubaccountId{constants.Carl_Num0},
		NegativeTncSubaccountIds:   []satypes.SubaccountId{constants.Carl_Num0},
		SubaccountOpenPositionInfo: clobtest.GetOpenPositionsFromSubaccounts(subaccounts),
	})
	require.NoError(t, err)

	// Queue more matches than the proposals below have room for. Whatever block 4 leaves out is replayed
	// in PrepareCheckState ahead of the step that gates withdrawals, so the gate sentinel only survives
	// block 5's truncation if it sits at the front of the operations queue.
	const numPairs = 20
	for i := uint32(0); i < numPairs; i++ {
		for _, order := range []clobtypes.Order{
			{
				OrderId:      clobtypes.OrderId{SubaccountId: constants.Alice_Num0, ClientId: i},
				Side:         clobtypes.Order_SIDE_SELL,
				Quantums:     100_000, // 0.001 BTC
				Subticks:     50_500_000_000,
				GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 15},
			},
			{
				OrderId:      clobtypes.OrderId{SubaccountId: constants.Dave_Num1, ClientId: i},
				Side:         clobtypes.Order_SIDE_BUY,
				Quantums:     100_000,
				Subticks:     50_500_000_000,
				GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 15},
			},
		} {
			for _, checkTx := range testapp.MustMakeCheckTxsWithClobMsg(ctx, tApp.App, *clobtypes.NewMsgPlaceOrder(order)) {
				require.True(t, tApp.CheckTx(checkTx).IsOK())
			}
		}
	}

	// Each pair is two placements and a match of roughly 700 bytes in all, so this fits a few pairs.
	const maxTxBytes = 6_000
	proposedOperations := func(resp abcitypes.ResponsePrepareProposal) []clobtypes.OperationRaw {
		for _, txBytes := range resp.Txs {
			tx, err := tApp.App.TxConfig().TxDecoder()(txBytes)
			if err != nil || len(tx.GetMsgs()) != 1 {
				continue
			}
			if msg, ok := tx.GetMsgs()[0].(*clobtypes.MsgProposedOperations); ok {
				return msg.OperationsQueue
			}
		}
		require.Fail(t, "proposal has no MsgProposedOperations")
		return nil
	}

	ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{
		BlockTime:                        ctx.BlockTime().Add(time.Second),
		RequestPrepareProposalMaxTxBytes: maxTxBytes,
		ValidateRespPrepare: func(checkCtx sdk.Context, resp abcitypes.ResponsePrepareProposal) bool {
			proposed := proposedOperations(resp)
			require.NotEmpty(t, proposed)
			require.Less(t, len(proposed), len(tApp.App.ClobKeeper.MemClob.GetOperationsRaw(checkCtx)))
			return false
		},
	})
	ctx = tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{
		BlockTime:                        ctx.BlockTime().Add(time.Second),
		RequestPrepareProposalMaxTxBytes: maxTxBytes,
		ValidateRespPrepare: func(checkCtx sdk.Context, resp abcitypes.ResponsePrepareProposal) bool {
			proposed := proposedOperations(resp)
			require.NotEmpty(t, proposed)
			require.Less(t, len(proposed), len(tApp.App.ClobKeeper.MemClob.GetOperationsRaw(checkCtx)))

			sentinel := proposed[0].GetMatch().GetMatchPerpetualDeleveraging()
			require.NotNil(t, sentinel, "the proposal must start with the withdrawal gate sentinel")
			require.Equal(t, constants.Carl_Num0, sentinel.Liquidated)
			require.Empty(t, sentinel.Fills)
			return false
		},
	})

	// Verify the negative-TNC withdrawal gate was persisted in state AND Alice's long-term order is still live.
	_, gateExists, err := tApp.App.SubaccountsKeeper.GetNegativeTncSubaccountSeenAtBlock(ctx, 0)
	require.NoError(t, err)
	require.True(t, gateExists, "negative-TNC withdrawal gate must be armed")

	_, ltExists := tApp.App.ClobKeeper.GetLongTermOrderPlacement(ctx, aliceLongTerm.OrderId)
	require.True(t, ltExists, "pre-existing long-term order must remain live in state")
}
