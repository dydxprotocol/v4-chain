package memclob

import (
	"math/big"
	"testing"

	"cosmossdk.io/log"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/dydxprotocol/v4-chain/protocol/mocks"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	sdktest "github.com/dydxprotocol/v4-chain/protocol/testutil/sdk"
	"github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	satypes "github.com/dydxprotocol/v4-chain/protocol/x/subaccounts/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestMemClob_MatchGroupBytesCapped(t *testing.T) {
	ctx, _, _ := sdktest.NewSdkContextWithMultistore()
	ctx = ctx.WithIsCheckTx(true).WithBlockHeight(10)

	mc := NewMemClobPriceTimePriority(false)
	mockKeeper := &mocks.MemClobKeeper{}
	mockKeeper.On("Logger", mock.Anything).Return(log.NewNopLogger()).Maybe()
	mockKeeper.On("GetOrderFillAmount", mock.Anything, mock.Anything).
		Return(false, satypes.BaseQuantums(0), uint32(0)).Maybe()
	mockKeeper.On("GetClobPair", mock.Anything, uint32(0)).Return(constants.ClobPair_Btc, true).Maybe()
	mockKeeper.On("MaybeValidateAuthenticators", mock.Anything, mock.Anything).Return(nil).Maybe()
	mockKeeper.On("AddOrderToOrderbookSubaccountUpdatesCheck", mock.Anything, mock.Anything, mock.Anything).
		Return(satypes.Success).Maybe()
	mockKeeper.On("ProcessSingleMatch", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(true, satypes.Success, satypes.Success, big.NewInt(0), nil).Maybe()
	mockKeeper.On("GetPerpetualClobPairStatus", mock.Anything, uint32(0)).
		Return(types.ClobPair_STATUS_ACTIVE, nil).Maybe()
	mockKeeper.On("SendOrderbookUpdates", mock.Anything, mock.Anything).Return().Maybe()
	mockKeeper.On("GetStatePosition", mock.Anything, mock.Anything, mock.Anything).
		Return(big.NewInt(0)).Maybe()

	mc.SetClobKeeper(mockKeeper)
	mc.CreateOrderbook(constants.ClobPair_Btc)

	// Place 60 padded 8 KiB resting short-term asks (~480 KiB total > MaxMatchGroupBytes = 256 KiB).
	const numMakers = 60
	paddedTx := make([]byte, types.MaxShortTermClobTxBytes)
	for i := uint32(0); i < numMakers; i++ {
		maker := types.Order{
			OrderId: types.OrderId{
				SubaccountId: constants.Alice_Num0,
				ClientId:     i,
				OrderFlags:   types.OrderIdFlags_ShortTerm,
				ClobPairId:   0,
			},
			Side:         types.Order_SIDE_SELL,
			Quantums:     10,
			Subticks:     50_000_000,
			GoodTilOneof: &types.Order_GoodTilBlock{GoodTilBlock: 40},
		}
		filled, status, _, err := mc.PlaceOrder(ctx.WithTxBytes(paddedTx), maker)
		require.NoError(t, err)
		require.Equal(t, types.Success, status)
		require.Zero(t, filled)
	}

	// Sweep all 60 makers with a single taker order. Matching must stop at MaxMatchGroupBytes,
	// commit the partial fills, and NOT rest a crossed taker remainder on the book.
	taker := types.Order{
		OrderId: types.OrderId{
			SubaccountId: constants.Bob_Num0,
			ClientId:     1,
			OrderFlags:   types.OrderIdFlags_ShortTerm,
			ClobPairId:   0,
		},
		Side:         types.Order_SIDE_BUY,
		Quantums:     uint64(numMakers) * 10,
		Subticks:     50_000_000,
		GoodTilOneof: &types.Order_GoodTilBlock{GoodTilBlock: 40},
	}
	filled, status, _, err := mc.PlaceOrder(ctx.WithTxBytes(make([]byte, 512)), taker)
	require.NoError(t, err)
	require.Equal(t, types.InternalError, status)
	require.Greater(t, filled, satypes.BaseQuantums(0))
	require.Less(t, filled, satypes.BaseQuantums(uint64(numMakers)*10))
	require.LessOrEqual(
		t,
		mc.operationsToPropose.EstimatedOperationsBytes(),
		types.MaxMatchGroupBytes+types.MaxShortTermClobTxBytes,
	)

	// Remaining asks stay resting and the taker did not rest as a crossed bid.
	ob := mc.mustGetOrderbook(0)
	_, hasBid := ob.getBestOrderOnSide(true)
	require.False(t, hasBid)
	_, hasAsk := ob.getBestOrderOnSide(false)
	require.True(t, hasAsk)
}

func TestMemClob_ReplayOperationsRespectsBudgetAndPreservesStatefulOrders(t *testing.T) {
	ctx, _, _ := sdktest.NewSdkContextWithMultistore()
	ctx = ctx.WithIsCheckTx(true).WithBlockHeight(10)

	mc := NewMemClobPriceTimePriority(true)
	mockKeeper := &mocks.MemClobKeeper{}
	mockKeeper.On("Logger", mock.Anything).Return(log.NewNopLogger()).Maybe()

	statefulOrder := types.Order{
		OrderId: types.OrderId{
			SubaccountId: constants.Bob_Num0,
			ClientId:     77,
			OrderFlags:   types.OrderIdFlags_LongTerm,
			ClobPairId:   0,
		},
		Side:         types.Order_SIDE_SELL,
		Quantums:     10,
		Subticks:     50_000_000,
		GoodTilOneof: &types.Order_GoodTilBlockTime{GoodTilBlockTime: 999999999},
	}
	mockKeeper.On("GetLongTermOrderPlacement", mock.Anything, statefulOrder.OrderId).
		Return(types.LongTermOrderPlacement{Order: statefulOrder}, true).Once()
	mockKeeper.On("AddPreexistingStatefulOrder", mock.Anything, &statefulOrder, mc).
		Return(satypes.BaseQuantums(0), types.Success, types.NewOffchainUpdates(), nil).Once()

	mc.SetClobKeeper(mockKeeper)
	mc.CreateOrderbook(constants.ClobPair_Btc)

	// Pre-fill the operations queue to >= MaxReplayOperationsBytes so the non-post-only replay pass
	// skips excess short-term orders (emitting BEST_EFFORT_CANCELED) while STILL replaying
	// committed PreexistingStatefulOrder entries.
	padded := make([]byte, types.MaxShortTermClobTxBytes)
	for i := uint32(0); mc.operationsToPropose.EstimatedOperationsBytes() < types.MaxReplayOperationsBytes; i++ {
		filler := types.Order{
			OrderId: types.OrderId{
				SubaccountId: constants.Bob_Num0,
				ClientId:     i,
				OrderFlags:   types.OrderIdFlags_ShortTerm,
				ClobPairId:   0,
			},
			Side:         types.Order_SIDE_SELL,
			Quantums:     10,
			Subticks:     50_000_000,
			GoodTilOneof: &types.Order_GoodTilBlock{GoodTilBlock: 40},
		}
		mc.operationsToPropose.MustAddShortTermOrderTxBytes(filler, padded)
		mc.operationsToPropose.MustAddShortTermOrderPlacementToOperationsQueue(filler)
	}

	skippedShortTerm := types.Order{
		OrderId: types.OrderId{
			SubaccountId: constants.Alice_Num0,
			ClientId:     1,
			OrderFlags:   types.OrderIdFlags_ShortTerm,
			ClobPairId:   0,
		},
		Side:         types.Order_SIDE_BUY,
		Quantums:     10,
		Subticks:     50_000_000,
		GoodTilOneof: &types.Order_GoodTilBlock{GoodTilBlock: 40},
	}
	localOps := []types.InternalOperation{
		types.NewShortTermOrderPlacementInternalOperation(skippedShortTerm),
		types.NewPreexistingStatefulOrderPlacementInternalOperation(statefulOrder),
	}
	txBytes := map[types.OrderHash][]byte{
		skippedShortTerm.GetOrderHash(): make([]byte, 256),
	}

	updates := mc.ReplayOperations(ctx, localOps, txBytes, types.NewOffchainUpdates(), false)
	mockKeeper.AssertNotCalled(t, "ReplayPlaceOrder", mock.Anything, mock.Anything)
	mockKeeper.AssertExpectations(t)

	// Skipped short-term order must emit an off-chain removal so the Indexer does not retain a phantom order.
	require.NotNil(t, updates)
	require.Len(t, updates.Messages, 1)
	require.Equal(t, skippedShortTerm.OrderId, updates.Messages[0].OrderId)
}

func TestMemClob_CrossingShortTermRejectedWhenQueueFull(t *testing.T) {
	ctx, _, _ := sdktest.NewSdkContextWithMultistore()
	ctx = ctx.WithIsCheckTx(true).WithBlockHeight(10)

	mc := NewMemClobPriceTimePriority(false)
	mockKeeper := &mocks.MemClobKeeper{}
	mockKeeper.On("Logger", mock.Anything).Return(log.NewNopLogger()).Maybe()
	mockKeeper.On("GetOrderFillAmount", mock.Anything, mock.Anything).
		Return(false, satypes.BaseQuantums(0), uint32(0)).Maybe()
	mockKeeper.On("GetClobPair", mock.Anything, uint32(0)).Return(constants.ClobPair_Btc, true).Maybe()
	mockKeeper.On("AddOrderToOrderbookSubaccountUpdatesCheck", mock.Anything, mock.Anything, mock.Anything).
		Return(satypes.Success).Maybe()
	mockKeeper.On("GetPerpetualClobPairStatus", mock.Anything, uint32(0)).
		Return(types.ClobPair_STATUS_ACTIVE, nil).Maybe()
	mockKeeper.On("SendOrderbookUpdates", mock.Anything, mock.Anything).Return().Maybe()

	mc.SetClobKeeper(mockKeeper)
	mc.CreateOrderbook(constants.ClobPair_Btc)

	// Place one resting ask.
	ask := types.Order{
		OrderId: types.OrderId{
			SubaccountId: constants.Alice_Num0,
			ClientId:     1,
			OrderFlags:   types.OrderIdFlags_ShortTerm,
			ClobPairId:   0,
		},
		Side:         types.Order_SIDE_SELL,
		Quantums:     10,
		Subticks:     50_000_000,
		GoodTilOneof: &types.Order_GoodTilBlock{GoodTilBlock: 40},
	}
	_, status, _, err := mc.PlaceOrder(ctx.WithTxBytes(make([]byte, 256)), ask)
	require.NoError(t, err)
	require.Equal(t, types.Success, status)

	// Fill operations queue to MaxCheckTxOperationsBytes.
	padded := make([]byte, types.MaxShortTermClobTxBytes)
	for i := uint32(100); mc.operationsToPropose.EstimatedOperationsBytes() < types.MaxCheckTxOperationsBytes; i++ {
		filler := types.Order{
			OrderId: types.OrderId{
				SubaccountId: constants.Bob_Num0,
				ClientId:     i,
				OrderFlags:   types.OrderIdFlags_ShortTerm,
				ClobPairId:   0,
			},
			Side:         types.Order_SIDE_SELL,
			Quantums:     10,
			Subticks:     60_000_000,
			GoodTilOneof: &types.Order_GoodTilBlock{GoodTilBlock: 40},
		}
		mc.operationsToPropose.MustAddShortTermOrderTxBytes(filler, padded)
		mc.operationsToPropose.MustAddShortTermOrderPlacementToOperationsQueue(filler)
	}

	// Non-reduce-only crossing short-term order must be rejected.
	crossing := types.Order{
		OrderId: types.OrderId{
			SubaccountId: constants.Bob_Num0,
			ClientId:     2,
			OrderFlags:   types.OrderIdFlags_ShortTerm,
			ClobPairId:   0,
		},
		Side:         types.Order_SIDE_BUY,
		Quantums:     10,
		Subticks:     50_000_000,
		GoodTilOneof: &types.Order_GoodTilBlock{GoodTilBlock: 40},
	}
	_, _, _, err = mc.PlaceOrder(ctx.WithTxBytes(make([]byte, 256)), crossing)
	require.ErrorIs(t, err, sdkerrors.ErrMempoolIsFull)

	// Non-crossing resting short-term order is still accepted.
	resting := crossing
	resting.OrderId.ClientId = 3
	resting.Subticks = 40_000_000
	_, status, _, err = mc.PlaceOrder(ctx.WithTxBytes(make([]byte, 256)), resting)
	require.NoError(t, err)
	require.Equal(t, types.Success, status)
}
