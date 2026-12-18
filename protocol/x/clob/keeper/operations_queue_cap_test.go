package keeper_test

import (
	"testing"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/dydxprotocol/v4-chain/protocol/mocks"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	"github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	satypes "github.com/dydxprotocol/v4-chain/protocol/x/subaccounts/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPlaceShortTermOrder_OperationsQueueCap(t *testing.T) {
	ks, ctx := setupShortTermOrderKeeper(t, constants.Alice_Num0_10_000USD, nil)
	k := ks.ClobKeeper
	// The token bucket holds one order and never refills.
	k.Flags.ShortTermTokenBucketEnabled = true
	k.Flags.ShortTermTokenBucketShadow = false
	k.Flags.ShortTermTokenBucketMinCapacity = 1
	k.Flags.ShortTermTokenBucketBurstBlocks = 0
	k.Flags.ShortTermTokenBucketVolumePerOrder = 0
	k.Flags.ShortTermTokenBucketCollateralPerOrder = 0

	memClob := &mocks.MemClob{}
	k.MemClob = memClob
	memClob.On("PlaceOrder", mock.Anything, mock.Anything).
		Return(satypes.BaseQuantums(0), types.Success, types.NewOffchainUpdates(), nil)

	refused := restingBuyOrder(constants.Alice_Num0, 0)
	memClob.On("OperationsQueueFullForTaker", refused).Return(true)
	accepted := restingBuyOrder(constants.Alice_Num0, 1)
	memClob.On("OperationsQueueFullForTaker", accepted).Return(false)
	reduceOnly := restingBuyOrder(constants.Alice_Num0, 2)
	reduceOnly.ReduceOnly = true
	reduceOnly.TimeInForce = types.Order_TIME_IN_FORCE_IOC

	k.Flags.OperationsQueueCapShadow = false
	_, _, err := k.PlaceShortTermOrder(ctx, &types.MsgPlaceOrder{Order: refused})
	require.ErrorIs(t, err, sdkerrors.ErrMempoolIsFull)
	memClob.AssertNotCalled(t, "PlaceOrder", mock.Anything, mock.Anything)

	// The refused order spent no token, so the bucket's one order is still there.
	_, _, err = k.PlaceShortTermOrder(ctx, &types.MsgPlaceOrder{Order: accepted})
	require.NoError(t, err)

	// A reduce-only order is never checked against the cap.
	_, _, err = k.PlaceShortTermOrder(ctx, &types.MsgPlaceOrder{Order: reduceOnly})
	require.NoError(t, err)
	memClob.AssertNotCalled(t, "OperationsQueueFullForTaker", reduceOnly)

	// In shadow mode the order that would be refused is placed.
	k.Flags.OperationsQueueCapShadow = true
	k.Flags.ShortTermTokenBucketEnabled = false
	_, _, err = k.PlaceShortTermOrder(ctx, &types.MsgPlaceOrder{Order: refused})
	require.NoError(t, err)
	memClob.AssertCalled(t, "PlaceOrder", mock.Anything, refused)
}
