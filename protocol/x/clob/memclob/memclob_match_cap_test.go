package memclob

import (
	"math/big"
	"testing"

	"cosmossdk.io/log"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/dydxprotocol/v4-chain/protocol/mocks"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	sdktest "github.com/dydxprotocol/v4-chain/protocol/testutil/sdk"
	"github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	satypes "github.com/dydxprotocol/v4-chain/protocol/x/subaccounts/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const matchCapPrice = types.Subticks(50_000_000)

func newMatchCapMemClob(
	t *testing.T,
	generateOffchainUpdates bool,
) (*MemClobPriceTimePriority, *mocks.MemClobKeeper, sdk.Context) {
	ctx, _, _ := sdktest.NewSdkContextWithMultistore()
	ctx = ctx.WithIsCheckTx(true).WithBlockHeight(10)

	mc := NewMemClobPriceTimePriority(generateOffchainUpdates)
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
	return mc, mockKeeper, ctx
}

func matchCapOrder(
	subaccountId satypes.SubaccountId,
	clientId uint32,
	side types.Order_Side,
	quantums uint64,
	subticks types.Subticks,
) types.Order {
	return types.Order{
		OrderId: types.OrderId{
			SubaccountId: subaccountId,
			ClientId:     clientId,
			OrderFlags:   types.OrderIdFlags_ShortTerm,
			ClobPairId:   0,
		},
		Side:         side,
		Quantums:     quantums,
		Subticks:     uint64(subticks),
		GoodTilOneof: &types.Order_GoodTilBlock{GoodTilBlock: 40},
	}
}

// placeMatchCapMakers rests `count` Short-Term orders of 10 quantums each, with txs of `txBytes` bytes.
func placeMatchCapMakers(
	t *testing.T,
	mc *MemClobPriceTimePriority,
	ctx sdk.Context,
	subaccountId satypes.SubaccountId,
	firstClientId uint32,
	count uint32,
	side types.Order_Side,
	subticks types.Subticks,
	txBytes int,
) {
	for i := uint32(0); i < count; i++ {
		maker := matchCapOrder(subaccountId, firstClientId+i, side, 10, subticks)
		filled, status, _, err := mc.PlaceOrder(ctx.WithTxBytes(make([]byte, txBytes)), maker)
		require.NoError(t, err)
		require.Equal(t, types.Success, status)
		require.Zero(t, filled)
	}
}

// fillOperationsQueue queues padded placements until the operations queue holds at least `bytes`.
func fillOperationsQueue(mc *MemClobPriceTimePriority, bytes int) {
	padded := make([]byte, types.MaxShortTermClobTxBytes)
	for i := uint32(1_000_000); mc.operationsToPropose.EstimatedOperationsBytes() < bytes; i++ {
		filler := matchCapOrder(constants.Dave_Num0, i, types.Order_SIDE_SELL, 10, 2*matchCapPrice)
		mc.operationsToPropose.MustAddShortTermOrderTxBytes(filler, padded)
		mc.operationsToPropose.MustAddShortTermOrderPlacementToOperationsQueue(filler)
	}
}

func removeMessagesFor(updates *types.OffchainUpdates, orderId types.OrderId) int {
	count := 0
	for _, message := range updates.Messages {
		if message.Type == types.RemoveMessageType && message.OrderId == orderId {
			count++
		}
	}
	return count
}

func TestMemClob_MatchGroupBytesCapped(t *testing.T) {
	mc, _, ctx := newMatchCapMemClob(t, false)

	// 60 padded 8 KiB resting asks (~480 KiB total > MaxMatchGroupBytes = 256 KiB).
	const numMakers = 60
	placeMatchCapMakers(
		t, mc, ctx, constants.Alice_Num0, 0, numMakers, types.Order_SIDE_SELL, matchCapPrice,
		types.MaxShortTermClobTxBytes,
	)

	// Matching must stop at MaxMatchGroupBytes, keep the partial fills, and not rest the crossed remainder.
	taker := matchCapOrder(constants.Bob_Num0, 1, types.Order_SIDE_BUY, numMakers*10, matchCapPrice)
	filled, status, _, err := mc.PlaceOrder(ctx.WithTxBytes(make([]byte, 512)), taker)
	require.NoError(t, err)
	require.Equal(t, types.MatchGroupByteLimitReached, status)
	require.Greater(t, filled, satypes.BaseQuantums(0))
	require.Less(t, filled, satypes.BaseQuantums(numMakers*10))
	require.LessOrEqual(t, mc.operationsToPropose.EstimatedOperationsBytes(), types.MaxMatchGroupBytes)

	ob := mc.mustGetOrderbook(0)
	_, hasBid := ob.getBestOrderOnSide(true)
	require.False(t, hasBid)
	_, hasAsk := ob.getBestOrderOnSide(false)
	require.True(t, hasAsk)
}

func TestMemClob_MatchGroupCap_RemovedMakerDoesNotEndSweep(t *testing.T) {
	mc, _, ctx := newMatchCapMemClob(t, false)

	// 31 padded makers fit under MaxMatchGroupBytes. The 32nd maker is the taker's own order, which
	// is removed as a self-trade and must not be what stops the sweep.
	placeMatchCapMakers(
		t, mc, ctx, constants.Alice_Num0, 0, 31, types.Order_SIDE_SELL, matchCapPrice, types.MaxShortTermClobTxBytes,
	)
	placeMatchCapMakers(
		t, mc, ctx, constants.Bob_Num0, 100, 1, types.Order_SIDE_SELL, matchCapPrice, types.MaxShortTermClobTxBytes,
	)
	placeMatchCapMakers(
		t, mc, ctx, constants.Alice_Num0, 200, 5, types.Order_SIDE_SELL, matchCapPrice, types.MaxShortTermClobTxBytes,
	)

	taker := matchCapOrder(constants.Bob_Num0, 1, types.Order_SIDE_BUY, 600, matchCapPrice)
	filled, status, _, err := mc.PlaceOrder(ctx.WithTxBytes(make([]byte, 512)), taker)
	require.NoError(t, err)
	require.Equal(t, types.MatchGroupByteLimitReached, status)
	require.Equal(t, satypes.BaseQuantums(310), filled)

	ownMaker := matchCapOrder(constants.Bob_Num0, 100, types.Order_SIDE_SELL, 10, matchCapPrice)
	require.False(t, mc.mustGetOrderbook(0).hasOrder(ownMaker.OrderId))
}

func TestMemClob_MatchGroupCap_ConditionalIocOrderIsRemoved(t *testing.T) {
	mc, _, ctx := newMatchCapMemClob(t, true)
	placeMatchCapMakers(
		t, mc, ctx, constants.Alice_Num0, 0, 60, types.Order_SIDE_SELL, matchCapPrice, types.MaxShortTermClobTxBytes,
	)

	// A triggered stop-market order. Its fills make it unplaceable once they commit, so the capped
	// remainder has to be removed from state like any other IOC remainder.
	taker := types.Order{
		OrderId: types.OrderId{
			SubaccountId: constants.Bob_Num0,
			ClientId:     1,
			OrderFlags:   types.OrderIdFlags_Conditional,
			ClobPairId:   0,
		},
		Side:                            types.Order_SIDE_BUY,
		Quantums:                        600,
		Subticks:                        uint64(matchCapPrice),
		GoodTilOneof:                    &types.Order_GoodTilBlockTime{GoodTilBlockTime: 999999999},
		TimeInForce:                     types.Order_TIME_IN_FORCE_IOC,
		ConditionType:                   types.Order_CONDITION_TYPE_STOP_LOSS,
		ConditionalOrderTriggerSubticks: uint64(matchCapPrice),
	}
	filled, status, updates, err := mc.PlaceOrder(ctx, taker)
	require.NoError(t, err)
	require.Equal(t, types.ImmediateOrCancelWouldRestOnBook, status)
	require.Greater(t, filled, satypes.BaseQuantums(0))
	require.Less(t, filled, satypes.BaseQuantums(600))
	require.True(t, mc.operationsToPropose.IsOrderRemovalInOperationsQueue(taker.OrderId))
	require.Equal(t, 1, removeMessagesFor(updates, taker.OrderId))
}

func TestMemClob_MatchGroupCap_LongTermOrderIsNotReportedRemoved(t *testing.T) {
	mc, _, ctx := newMatchCapMemClob(t, true)
	placeMatchCapMakers(
		t, mc, ctx, constants.Alice_Num0, 0, 60, types.Order_SIDE_SELL, matchCapPrice, types.MaxShortTermClobTxBytes,
	)

	// The order stays in state and is placed again on replay, so neither the Indexer nor the
	// operations queue is told it was removed.
	taker := types.Order{
		OrderId: types.OrderId{
			SubaccountId: constants.Bob_Num0,
			ClientId:     1,
			OrderFlags:   types.OrderIdFlags_LongTerm,
			ClobPairId:   0,
		},
		Side:         types.Order_SIDE_BUY,
		Quantums:     600,
		Subticks:     uint64(matchCapPrice),
		GoodTilOneof: &types.Order_GoodTilBlockTime{GoodTilBlockTime: 999999999},
	}
	filled, status, updates, err := mc.PlaceOrder(ctx, taker)
	require.NoError(t, err)
	require.Equal(t, types.MatchGroupByteLimitReached, status)
	require.Greater(t, filled, satypes.BaseQuantums(0))
	require.False(t, mc.operationsToPropose.IsOrderRemovalInOperationsQueue(taker.OrderId))
	require.Zero(t, removeMessagesFor(updates, taker.OrderId))
	require.False(t, mc.mustGetOrderbook(0).hasOrder(taker.OrderId))

	queuedForReplay := false
	for _, operation := range mc.operationsToPropose.OperationsQueue {
		if orderId := operation.GetPreexistingStatefulOrder(); orderId != nil && *orderId == taker.OrderId {
			queuedForReplay = true
		}
	}
	require.True(t, queuedForReplay)
}

func TestMemClob_LiquidationSkipsOversizedMakers(t *testing.T) {
	mc, _, ctx := newMatchCapMemClob(t, false)

	// A padded wall at the best bid, with unpadded bids one tick-equivalent below it.
	placeMatchCapMakers(
		t, mc, ctx, constants.Alice_Num0, 0, 10, types.Order_SIDE_BUY, matchCapPrice, types.MaxShortTermClobTxBytes,
	)
	placeMatchCapMakers(
		t, mc, ctx, constants.Alice_Num0, 100, 3, types.Order_SIDE_BUY, matchCapPrice-1_000, 256,
	)

	liquidation := types.NewLiquidationOrder(
		constants.Carl_Num0, constants.ClobPair_Btc, false, 130, matchCapPrice-2_000,
	)
	filled, status, _, err := mc.PlacePerpetualLiquidation(ctx, *liquidation)
	require.NoError(t, err)
	require.Equal(t, types.Success, status)
	require.Equal(t, satypes.BaseQuantums(30), filled)
	require.Less(t, mc.operationsToPropose.EstimatedOperationsBytes(), 2*types.MaxLiquidationMakerTxBytes)

	// The padded makers are still resting.
	bestBid, hasBid := mc.mustGetOrderbook(0).getBestOrderOnSide(true)
	require.True(t, hasBid)
	require.Equal(t, uint64(matchCapPrice), bestBid.Value.Order.Subticks)
}

func TestMemClob_LiquidationGetsOneFillOnceQueueIsFull(t *testing.T) {
	mc, _, ctx := newMatchCapMemClob(t, false)
	placeMatchCapMakers(t, mc, ctx, constants.Alice_Num0, 0, 5, types.Order_SIDE_BUY, matchCapPrice, 256)
	fillOperationsQueue(mc, types.MaxOperationsBytesAfterLiquidations)

	liquidation := types.NewLiquidationOrder(constants.Carl_Num0, constants.ClobPair_Btc, false, 50, matchCapPrice)
	filled, status, _, err := mc.PlacePerpetualLiquidation(ctx, *liquidation)
	require.NoError(t, err)
	require.Equal(t, types.MatchGroupByteLimitReached, status)
	require.Equal(t, satypes.BaseQuantums(10), filled)
}

func TestMemClob_ReplayOperationsPastBudgetDropsOnlyOrdersThatWouldMatch(t *testing.T) {
	mc, mockKeeper, ctx := newMatchCapMemClob(t, true)

	statefulOrder := types.Order{
		OrderId: types.OrderId{
			SubaccountId: constants.Bob_Num0,
			ClientId:     77,
			OrderFlags:   types.OrderIdFlags_LongTerm,
			ClobPairId:   0,
		},
		Side:         types.Order_SIDE_SELL,
		Quantums:     10,
		Subticks:     uint64(matchCapPrice),
		GoodTilOneof: &types.Order_GoodTilBlockTime{GoodTilBlockTime: 999999999},
	}
	mockKeeper.On("GetLongTermOrderPlacement", mock.Anything, statefulOrder.OrderId).
		Return(types.LongTermOrderPlacement{Order: statefulOrder}, true).Once()
	mockKeeper.On("AddPreexistingStatefulOrder", mock.Anything, &statefulOrder, mc).
		Return(satypes.BaseQuantums(0), types.Success, types.NewOffchainUpdates(), nil).Once()

	placeMatchCapMakers(t, mc, ctx, constants.Alice_Num0, 0, 1, types.Order_SIDE_SELL, matchCapPrice, 256)
	fillOperationsQueue(mc, types.MaxReplayOperationsBytes)

	crossing := matchCapOrder(constants.Carl_Num0, 1, types.Order_SIDE_BUY, 10, matchCapPrice)
	resting := matchCapOrder(constants.Carl_Num0, 2, types.Order_SIDE_BUY, 10, matchCapPrice-1_000)
	// Expired at the committed height: the normal path rejects it and PurgeInvalidMemclobState owns
	// the Indexer message.
	expired := matchCapOrder(constants.Carl_Num0, 3, types.Order_SIDE_BUY, 10, matchCapPrice)
	expired.GoodTilOneof = &types.Order_GoodTilBlock{GoodTilBlock: 10}

	mockKeeper.On("ReplayPlaceOrder", mock.Anything, types.NewMsgPlaceOrder(resting)).
		Return(satypes.BaseQuantums(0), types.Success, types.NewOffchainUpdates(), nil).Once()
	var noUpdates *types.OffchainUpdates
	mockKeeper.On("ReplayPlaceOrder", mock.Anything, types.NewMsgPlaceOrder(expired)).
		Return(satypes.BaseQuantums(0), types.OrderStatus(0), noUpdates, types.ErrHeightExceedsGoodTilBlock).
		Once()

	localOps := []types.InternalOperation{
		types.NewShortTermOrderPlacementInternalOperation(crossing),
		types.NewShortTermOrderPlacementInternalOperation(resting),
		types.NewShortTermOrderPlacementInternalOperation(expired),
		types.NewPreexistingStatefulOrderPlacementInternalOperation(statefulOrder),
	}
	txBytes := map[types.OrderHash][]byte{
		crossing.GetOrderHash(): make([]byte, 256),
		resting.GetOrderHash():  make([]byte, 256),
		expired.GetOrderHash():  make([]byte, 256),
	}

	updates := mc.ReplayOperations(ctx, localOps, txBytes, types.NewOffchainUpdates(), false)
	mockKeeper.AssertExpectations(t)
	mockKeeper.AssertNotCalled(t, "ReplayPlaceOrder", mock.Anything, types.NewMsgPlaceOrder(crossing))

	require.Equal(t, 1, removeMessagesFor(updates, crossing.OrderId))
	require.Zero(t, removeMessagesFor(updates, resting.OrderId))
	require.Zero(t, removeMessagesFor(updates, expired.OrderId))
}

func TestMemClob_ReplayOperationsPastBudgetDropsReplacedOrderWithItsReplacement(t *testing.T) {
	mc, mockKeeper, ctx := newMatchCapMemClob(t, true)
	placeMatchCapMakers(t, mc, ctx, constants.Alice_Num0, 0, 1, types.Order_SIDE_SELL, matchCapPrice, 256)
	fillOperationsQueue(mc, types.MaxReplayOperationsBytes)

	replaced := matchCapOrder(constants.Carl_Num0, 1, types.Order_SIDE_BUY, 10, matchCapPrice-1_000)
	replacement := matchCapOrder(constants.Carl_Num0, 1, types.Order_SIDE_BUY, 10, matchCapPrice)
	replacement.GoodTilOneof = &types.Order_GoodTilBlock{GoodTilBlock: 41}

	restedBeforeDrop := false
	mockKeeper.On("ReplayPlaceOrder", mock.Anything, types.NewMsgPlaceOrder(replaced)).
		Run(func(mock.Arguments) {
			_, _, _, _ = mc.PlaceOrder(ctx.WithTxBytes(make([]byte, 256)), replaced)
			restedBeforeDrop = mc.mustGetOrderbook(0).hasOrder(replaced.OrderId)
		}).
		Return(satypes.BaseQuantums(0), types.Success, types.NewOffchainUpdates(), nil).Once()

	localOps := []types.InternalOperation{
		types.NewShortTermOrderPlacementInternalOperation(replaced),
		types.NewShortTermOrderPlacementInternalOperation(replacement),
	}
	txBytes := map[types.OrderHash][]byte{
		replaced.GetOrderHash():    make([]byte, 256),
		replacement.GetOrderHash(): make([]byte, 256),
	}

	updates := mc.ReplayOperations(ctx, localOps, txBytes, types.NewOffchainUpdates(), false)
	mockKeeper.AssertExpectations(t)
	mockKeeper.AssertNotCalled(t, "ReplayPlaceOrder", mock.Anything, types.NewMsgPlaceOrder(replacement))

	require.True(t, restedBeforeDrop)
	require.False(t, mc.mustGetOrderbook(0).hasOrder(replaced.OrderId))
	require.Equal(t, 1, removeMessagesFor(updates, replaced.OrderId))
}

func TestMemClob_OperationsQueueFullForTaker(t *testing.T) {
	mc, _, ctx := newMatchCapMemClob(t, false)
	placeMatchCapMakers(t, mc, ctx, constants.Alice_Num0, 0, 1, types.Order_SIDE_SELL, matchCapPrice, 256)

	crossing := matchCapOrder(constants.Bob_Num0, 1, types.Order_SIDE_BUY, 10, matchCapPrice)
	resting := matchCapOrder(constants.Bob_Num0, 2, types.Order_SIDE_BUY, 10, matchCapPrice-1_000)
	require.False(t, mc.OperationsQueueFullForTaker(crossing))

	fillOperationsQueue(mc, types.MaxCheckTxOperationsBytes)
	require.True(t, mc.OperationsQueueFullForTaker(crossing))
	require.False(t, mc.OperationsQueueFullForTaker(resting))
}
