package ante_test

import (
	"testing"

	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/log"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	"github.com/cosmos/cosmos-sdk/testutil/testdata"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	"github.com/dydxprotocol/v4-chain/protocol/mocks"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	sdktest "github.com/dydxprotocol/v4-chain/protocol/testutil/sdk"
	txtest "github.com/dydxprotocol/v4-chain/protocol/testutil/sdk/tx"
	"github.com/dydxprotocol/v4-chain/protocol/x/clob/ante"
	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	satypes "github.com/dydxprotocol/v4-chain/protocol/x/subaccounts/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type TestCase struct {
	msgs                      []sdk.Msg
	setupMocks                func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper)
	useWithIsCheckTxContext   bool
	useWithIsRecheckTxContext bool
	isSimulate                bool
	timeoutHeight             uint64
	// txBytesLen overrides the default (1-byte) tx bytes length when > 0.
	txBytesLen           int
	expectedErr          error
	additionalAssertions func(ctx sdk.Context, mck *mocks.ClobKeeper)
}

func runTestCase(t *testing.T, tc TestCase) {
	// Setup Test Context.
	ctx, _, _ := sdktest.NewSdkContextWithMultistore()

	if tc.useWithIsCheckTxContext {
		ctx = ctx.WithIsCheckTx(tc.useWithIsCheckTxContext)
	}

	if tc.useWithIsRecheckTxContext {
		ctx = ctx.WithIsReCheckTx(tc.useWithIsRecheckTxContext)
	}

	if tc.useWithIsRecheckTxContext && tc.useWithIsCheckTxContext {
		t.Error("Expected only one of useWithIsCheckTxContext or useWithIsCheckTxContext to be true")
	}

	if tc.txBytesLen > 0 {
		ctx = ctx.WithTxBytes(make([]byte, tc.txBytesLen))
	}

	// Setup AnteHandler.
	mockClobKeeper := &mocks.ClobKeeper{}
	mockClobKeeper.On("Logger", mock.Anything).Return(log.NewNopLogger()).Maybe()
	mockClobKeeper.On("IsInMemStructuresInitialized").Return(true).Maybe()
	mockSendingKeeper := &mocks.SendingKeeper{}
	cd := ante.NewClobDecorator(mockClobKeeper, mockSendingKeeper)
	antehandler := sdk.ChainAnteDecorators(cd)
	if tc.setupMocks != nil {
		tc.setupMocks(ctx, mockClobKeeper, mockSendingKeeper)
	}

	// Create Test Transaction.
	priv1, _, _ := testdata.KeyTestPubAddr()
	privs, accNums, accSeqs := []cryptotypes.PrivKey{priv1}, []uint64{0}, []uint64{0}
	tx, err := txtest.CreateTestTx(privs, accNums, accSeqs, "dydx", tc.msgs, tc.timeoutHeight)
	require.NoError(t, err)

	// Call Antehandler.
	_, err = antehandler(ctx, tx, tc.isSimulate)

	// Assert error expectations.
	if tc.expectedErr != nil {
		require.ErrorIs(t, tc.expectedErr, err)
	} else {
		require.NoError(t, err)
	}

	// Assert mock expectations.
	result := mockClobKeeper.AssertExpectations(t)
	require.True(t, result)

	if tc.additionalAssertions != nil {
		tc.additionalAssertions(ctx, mockClobKeeper)
	}
}

func TestClobDecorator_MsgPlaceOrder(t *testing.T) {
	tests := map[string]TestCase{
		"Successfully places a short term order using a single message": {
			msgs: []sdk.Msg{constants.Msg_PlaceOrder},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("PlaceShortTermOrder",
					ctx,
					constants.Msg_PlaceOrder,
				).Return(
					satypes.BaseQuantums(0),
					clobtypes.Success,
					nil,
				)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             nil,
		},
		"Successfully places a stateful order using a single message": {
			msgs: []sdk.Msg{constants.Msg_PlaceOrder_LongTerm},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("PlaceStatefulOrder",
					ctx,
					constants.Msg_PlaceOrder_LongTerm,
					false,
				).Return(
					nil,
				)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             nil,
		},
		"Successfully places multiple stateful orders within the same transaction": {
			msgs: []sdk.Msg{constants.Msg_PlaceOrder_LongTerm, constants.Msg_PlaceOrder_LongTerm},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On(
					"PlaceStatefulOrder",
					ctx,
					constants.Msg_PlaceOrder_LongTerm,
					false,
				).Return(
					nil,
				)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             nil,
		},
		"Successfully places transfer and stateful order within the same transaction": {
			msgs: []sdk.Msg{constants.Msg_Transfer, constants.Msg_PlaceOrder_LongTerm},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				isBranchedCtx := mock.MatchedBy(func(got sdk.Context) bool {
					return got.MultiStore() != ctx.MultiStore()
				})
				mck.On(
					"PlaceStatefulOrder",
					isBranchedCtx,
					constants.Msg_PlaceOrder_LongTerm,
					false,
				).Return(
					nil,
				)
				sendingmck.On(
					"ProcessTransfer",
					isBranchedCtx,
					constants.Msg_Transfer.Transfer,
				).Return(
					nil,
				)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             nil,
		},
		"Successfully places a conditional order using a single message": {
			msgs: []sdk.Msg{constants.Msg_PlaceOrder_Conditional},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("PlaceStatefulOrder",
					ctx,
					constants.Msg_PlaceOrder_Conditional,
					false,
				).Return(
					nil,
				)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             nil,
		},
		"PlaceShortTermOrder is not called on keeper during deliver": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder},
			useWithIsCheckTxContext: false,
			expectedErr:             nil,
		},
		"PlaceShortTermOrder is not called on keeper during simulate": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder},
			useWithIsCheckTxContext: false,
			isSimulate:              true,
			expectedErr:             nil,
		},
		"PlaceShortTermOrder is not called on keeper during re-check": {
			msgs:                      []sdk.Msg{constants.Msg_PlaceOrder},
			useWithIsCheckTxContext:   false,
			useWithIsRecheckTxContext: true,
			isSimulate:                false,
			expectedErr:               nil,
		},
		"PlaceStatefulOrder is not called on keeper during deliver": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder_LongTerm},
			useWithIsCheckTxContext: false,
			expectedErr:             nil,
		},
		"PlaceStatefulOrder is not called on keeper during simulate": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder_LongTerm},
			useWithIsCheckTxContext: false,
			isSimulate:              true,
			expectedErr:             nil,
		},
		"PlaceStatefulOrder is called on keeper during re-check": {
			msgs: []sdk.Msg{constants.Msg_PlaceOrder_LongTerm},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("PlaceStatefulOrder",
					ctx,
					constants.Msg_PlaceOrder_LongTerm,
					false,
				).Return(
					nil,
				)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             nil,
		},
		"Fails if PlaceShortTermOrder returns an error": {
			msgs: []sdk.Msg{constants.Msg_PlaceOrder},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("PlaceShortTermOrder",
					ctx,
					constants.Msg_PlaceOrder,
				).Return(
					satypes.BaseQuantums(0),
					clobtypes.OrderStatus(0),
					clobtypes.ErrHeightExceedsGoodTilBlock,
				)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             clobtypes.ErrHeightExceedsGoodTilBlock,
		},
		"Fails if PlaceStatefulOrder returns an error": {
			msgs: []sdk.Msg{constants.Msg_PlaceOrder_LongTerm},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("PlaceStatefulOrder",
					ctx,
					constants.Msg_PlaceOrder_LongTerm,
					false,
				).Return(
					clobtypes.ErrGoodTilBlockTimeExceedsStatefulOrderTimeWindow,
				)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             clobtypes.ErrGoodTilBlockTimeExceedsStatefulOrderTimeWindow,
		},
		"Fails if there are multiple off-chain places": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder, constants.Msg_PlaceOrder},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
		"Fails if there is a mix of long term and short term orders": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder, constants.Msg_PlaceOrder_LongTerm},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
		"Fails if there is a mix of conditional and short term orders": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder, constants.Msg_PlaceOrder_Conditional},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
		"Fails if there are a mix of off-chain and on-chain messages": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder, constants.Msg_Send},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
		"Fails if there are multiple transfer messages": {
			msgs: []sdk.Msg{
				constants.Msg_Transfer, constants.Msg_Transfer, constants.Msg_PlaceOrder_LongTerm,
			},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
		"Fails if there are non CLOB, non transfer messages": {
			msgs: []sdk.Msg{
				constants.Msg_Transfer, constants.Msg_Send,
			},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
		// Test for hotfix.
		"PlaceShortTermOrder is not called on keeper CheckTx if transaction timeout height < goodTilBlock": {
			msgs:                      []sdk.Msg{constants.Msg_PlaceOrder},
			useWithIsCheckTxContext:   true,
			useWithIsRecheckTxContext: false,
			isSimulate:                false,
			expectedErr: errorsmod.Wrap(
				sdkerrors.ErrInvalidRequest,
				"a short term place order message may not have a timeout height less than goodTilBlock",
			),
			timeoutHeight: uint64(constants.Msg_PlaceOrder.Order.GetGoodTilBlock() - 1),
			additionalAssertions: func(ctx sdk.Context, mck *mocks.ClobKeeper) {
				mck.AssertNotCalled(
					t,
					"PlaceShortTermOrder",
					ctx,
					constants.Msg_PlaceOrder,
				)
			},
		},
		"Successfully places a short term order using a single message with timeout height >= goodTilBlock": {
			msgs: []sdk.Msg{constants.Msg_PlaceOrder},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("PlaceShortTermOrder",
					ctx,
					constants.Msg_PlaceOrder,
				).Return(
					satypes.BaseQuantums(0),
					clobtypes.Success,
					nil,
				)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             nil,
			timeoutHeight:           uint64(constants.Msg_PlaceOrder.Order.GetGoodTilBlock()),
		},
	}

	// Run tests.
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runTestCase(t, tc)
		})
	}
}

func TestIsShortTermClobTransaction(t *testing.T) {
	tests := map[string]struct {
		msgs           []sdk.Msg
		expectedResult bool
		expectedErr    error
	}{
		"Returns false for MsgSend": {
			msgs:           []sdk.Msg{constants.Msg_Send},
			expectedResult: false,
			expectedErr:    nil,
		},
		"Returns false for MsgTransfer": {
			msgs:           []sdk.Msg{constants.Msg_Transfer},
			expectedResult: false,
			expectedErr:    nil,
		},
		"Returns false for no messages": {
			msgs:           []sdk.Msg{},
			expectedResult: false,
			expectedErr:    nil,
		},
		"Returns false and error for multiple `PlaceOrder` message": {
			msgs:           []sdk.Msg{constants.Msg_PlaceOrder_LongTerm, constants.Msg_PlaceOrder},
			expectedResult: false,
			expectedErr:    sdkerrors.ErrInvalidRequest,
		},
		"Returns false and error for multiple `CancelOrder` messages": {
			msgs:           []sdk.Msg{constants.Msg_CancelOrder_LongTerm, constants.Msg_CancelOrder},
			expectedResult: false,
			expectedErr:    sdkerrors.ErrInvalidRequest,
		},
		"Returns false and error for mix of `PlaceOrder` and `CancelOrder` messages": {
			msgs:           []sdk.Msg{constants.Msg_PlaceOrder, constants.Msg_CancelOrder},
			expectedResult: false,
			expectedErr:    sdkerrors.ErrInvalidRequest,
		},
		"Returns false and error for mix of `MsgSend` and `PlaceOrder` messages": {
			msgs:           []sdk.Msg{constants.Msg_Send, constants.Msg_PlaceOrder},
			expectedResult: false,
			expectedErr:    sdkerrors.ErrInvalidRequest,
		},
		"Returns true for a Short-Term `CancelOrder` message": {
			msgs:           []sdk.Msg{constants.Msg_CancelOrder},
			expectedResult: true,
			expectedErr:    nil,
		},
		"Returns true for a Short-Term `PlaceOrder` message": {
			msgs:           []sdk.Msg{constants.Msg_PlaceOrder},
			expectedResult: true,
			expectedErr:    nil,
		},
		"Returns false for a Stateful `PlaceOrder` message": {
			msgs:           []sdk.Msg{constants.Msg_PlaceOrder_LongTerm},
			expectedResult: false,
			expectedErr:    nil,
		},
		"Returns false for a Stateful `CancelOrder` message": {
			msgs:           []sdk.Msg{constants.Msg_CancelOrder_LongTerm},
			expectedResult: false,
			expectedErr:    nil,
		},
		"Returns false for a Conditional `PlaceOrder` message": {
			msgs:           []sdk.Msg{constants.Msg_PlaceOrder_Conditional},
			expectedResult: false,
			expectedErr:    nil,
		},
		"Returns false for a Conditional `CancelOrder` message": {
			msgs:           []sdk.Msg{constants.Msg_CancelOrder_Conditional},
			expectedResult: false,
			expectedErr:    nil,
		},
	}

	// Run tests.
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// Initialize some test setup which builds a test transaction from a slice of messages.
			var reg codectypes.InterfaceRegistry
			protoCfg := authtx.NewTxConfig(codec.NewProtoCodec(reg), authtx.DefaultSignModes)
			builder := protoCfg.NewTxBuilder()
			err := builder.SetMsgs(tc.msgs...)
			require.NoError(t, err)
			tx := builder.GetTx()
			ctx, _, _ := sdktest.NewSdkContextWithMultistore()

			// Invoke the function under test.
			result, err := ante.IsShortTermClobMsgTx(ctx, tx)

			// Assert the results.
			require.Equal(t, tc.expectedResult, result)
			require.ErrorIs(t, tc.expectedErr, err)
		})
	}
}

func TestIsValidClobTransaction(t *testing.T) {
	tests := map[string]struct {
		msgs           []sdk.Msg
		expectedResult bool
		expectedErr    error
	}{
		"Failure on non CLOB msg": {
			msgs:        []sdk.Msg{constants.Msg_Send},
			expectedErr: sdkerrors.ErrInvalidRequest,
		},
		"Failure on mixing long term and short term `PlaceOrder` messages": {
			msgs:        []sdk.Msg{constants.Msg_PlaceOrder_LongTerm, constants.Msg_PlaceOrder},
			expectedErr: sdkerrors.ErrInvalidRequest,
		},
		"Failure on mixing long term and short term `CancelOrder` messages": {
			msgs:        []sdk.Msg{constants.Msg_CancelOrder_LongTerm, constants.Msg_CancelOrder},
			expectedErr: sdkerrors.ErrInvalidRequest,
		},
		"Success on multiple long term `PlaceOrder` messages": {
			msgs:        []sdk.Msg{constants.Msg_PlaceOrder_LongTerm, constants.Msg_PlaceOrder_LongTerm},
			expectedErr: nil,
		},
		"Success on mix of long term `PlaceOrder` and `CancelOrder` messages": {
			msgs:        []sdk.Msg{constants.Msg_PlaceOrder_LongTerm, constants.Msg_CancelOrder_LongTerm},
			expectedErr: nil,
		},
		"Success on mix of long term `PlaceOrder` and `Transfer` messages": {
			msgs:        []sdk.Msg{constants.Msg_Transfer, constants.Msg_PlaceOrder_LongTerm},
			expectedErr: nil,
		},
		"Failure on mix of long term `PlaceOrder` and `MsgSend` messages": {
			msgs:        []sdk.Msg{constants.Msg_PlaceOrder_LongTerm, constants.Msg_Send},
			expectedErr: sdkerrors.ErrInvalidRequest,
		},
		"Failure on mix of long term `CancelOrder` and `MsgSend` messages": {
			msgs:        []sdk.Msg{constants.Msg_CancelOrder_LongTerm, constants.Msg_Send},
			expectedErr: sdkerrors.ErrInvalidRequest,
		},
		"Failure on more than one `Transfer` msg": {
			msgs:        []sdk.Msg{constants.Msg_Transfer, constants.Msg_Transfer, constants.Msg_PlaceOrder_LongTerm},
			expectedErr: sdkerrors.ErrInvalidRequest,
		},
		"Failure on  mix of non CLOB and `PlaceOrder` messages": {
			msgs:        []sdk.Msg{constants.Msg_Send, constants.Msg_PlaceOrder},
			expectedErr: sdkerrors.ErrInvalidRequest,
		},
		"Success for a Short-Term `CancelOrder` message": {
			msgs:        []sdk.Msg{constants.Msg_CancelOrder},
			expectedErr: nil,
		},
		"Success for a Short-Term `PlaceOrder` message": {
			msgs:        []sdk.Msg{constants.Msg_PlaceOrder},
			expectedErr: nil,
		},
		"Success for a Stateful `PlaceOrder` message": {
			msgs:        []sdk.Msg{constants.Msg_PlaceOrder_LongTerm},
			expectedErr: nil,
		},
		"Success for a Stateful `CancelOrder` message": {
			msgs:        []sdk.Msg{constants.Msg_CancelOrder_LongTerm},
			expectedErr: nil,
		},
		"Success for a Conditional `PlaceOrder` message": {
			msgs:        []sdk.Msg{constants.Msg_PlaceOrder_Conditional},
			expectedErr: nil,
		},
		"Success for a Conditional `CancelOrder` message": {
			msgs:        []sdk.Msg{constants.Msg_CancelOrder_Conditional},
			expectedErr: nil,
		},
	}

	// Run tests.
	for name, tc := range tests {
		t.Run(
			name, func(t *testing.T) {
				// Initialize some test setup which builds a test transaction from a slice of messages.
				var reg codectypes.InterfaceRegistry
				protoCfg := authtx.NewTxConfig(codec.NewProtoCodec(reg), authtx.DefaultSignModes)
				builder := protoCfg.NewTxBuilder()
				err := builder.SetMsgs(tc.msgs...)
				require.NoError(t, err)
				tx := builder.GetTx()

				// Invoke the function under test.
				err = ante.ValidateMsgsInClobTx(tx)

				// Assert the results.
				require.ErrorIs(t, tc.expectedErr, err)
			},
		)
	}
}

// TestClobDecorator_ValidatesMsgsInAllModes proves that `ValidateMsgsInClobTx` is enforced by the
// ante decorator in every mode (DeliverTx, simulation, and ReCheckTx), not only CheckTx, and that
// rejection happens before any order placement/cancelation keeper call.
func TestClobDecorator_ValidatesMsgsInAllModes(t *testing.T) {
	rejectedMixedMsgs := []sdk.Msg{constants.Msg_PlaceOrder_LongTerm, constants.Msg_Send}
	validSingleMsg := []sdk.Msg{constants.Msg_PlaceOrder_LongTerm}
	validComboMsgs := []sdk.Msg{constants.Msg_PlaceOrder_LongTerm, constants.Msg_Transfer}

	assertNoPlacementCalls := func(ctx sdk.Context, mck *mocks.ClobKeeper) {
		mck.AssertNotCalled(t, "PlaceStatefulOrder", ctx, constants.Msg_PlaceOrder_LongTerm, false)
		mck.AssertNotCalled(t, "PlaceShortTermOrder", ctx, constants.Msg_PlaceOrder_LongTerm)
	}

	tests := map[string]TestCase{
		"DeliverTx: rejects mixed clob tx with a disallowed message": {
			msgs:                    rejectedMixedMsgs,
			useWithIsCheckTxContext: false,
			expectedErr:             sdkerrors.ErrInvalidRequest,
			additionalAssertions:    assertNoPlacementCalls,
		},
		"DeliverTx: accepts a single valid stateful PlaceOrder without placing it": {
			msgs:                    validSingleMsg,
			useWithIsCheckTxContext: false,
			expectedErr:             nil,
			additionalAssertions:    assertNoPlacementCalls,
		},
		"DeliverTx: accepts a valid stateful PlaceOrder + Transfer combo without placing it": {
			msgs:                    validComboMsgs,
			useWithIsCheckTxContext: false,
			expectedErr:             nil,
			additionalAssertions:    assertNoPlacementCalls,
		},
		"Simulate: rejects mixed clob tx with a disallowed message": {
			msgs:                    rejectedMixedMsgs,
			useWithIsCheckTxContext: false,
			isSimulate:              true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
			additionalAssertions:    assertNoPlacementCalls,
		},
		"Simulate: accepts a single valid stateful PlaceOrder without placing it": {
			msgs:                    validSingleMsg,
			useWithIsCheckTxContext: false,
			isSimulate:              true,
			expectedErr:             nil,
			additionalAssertions:    assertNoPlacementCalls,
		},
		"Simulate: accepts a valid stateful PlaceOrder + Transfer combo without placing it": {
			msgs:                    validComboMsgs,
			useWithIsCheckTxContext: false,
			isSimulate:              true,
			expectedErr:             nil,
			additionalAssertions:    assertNoPlacementCalls,
		},
		"ReCheckTx: rejects mixed clob tx with a disallowed message": {
			msgs:                      rejectedMixedMsgs,
			useWithIsRecheckTxContext: true,
			expectedErr:               sdkerrors.ErrInvalidRequest,
			additionalAssertions:      assertNoPlacementCalls,
		},
		"ReCheckTx: places a single valid stateful order": {
			msgs: validSingleMsg,
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("PlaceStatefulOrder", ctx, constants.Msg_PlaceOrder_LongTerm, false).Return(nil)
			},
			useWithIsRecheckTxContext: true,
			expectedErr:               nil,
		},
		"ReCheckTx: places a valid stateful order + transfer combo": {
			msgs: validComboMsgs,
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				isBranchedCtx := mock.MatchedBy(func(got sdk.Context) bool {
					return got.MultiStore() != ctx.MultiStore()
				})
				mck.On("PlaceStatefulOrder", isBranchedCtx, constants.Msg_PlaceOrder_LongTerm, false).Return(nil)
				sendingmck.On("ProcessTransfer", isBranchedCtx, constants.Msg_Transfer.Transfer).Return(nil)
			},
			useWithIsRecheckTxContext: true,
			expectedErr:               nil,
		},
	}

	// Run tests.
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runTestCase(t, tc)
		})
	}
}

func TestClobDecorator_RejectsOversizedShortTermTx(t *testing.T) {
	placeShortTermOrderMocks := func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
		mck.On("PlaceShortTermOrder",
			ctx,
			constants.Msg_PlaceOrder,
		).Return(
			satypes.BaseQuantums(0),
			clobtypes.Success,
			nil,
		)
	}
	placeStatefulOrderMocks := func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
		mck.On("PlaceStatefulOrder",
			ctx,
			constants.Msg_PlaceOrder_LongTerm,
			false,
		).Return(
			nil,
		)
	}

	tests := map[string]TestCase{
		"Rejects a short term tx over the byte limit on initial CheckTx": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder},
			useWithIsCheckTxContext: true,
			txBytesLen:              clobtypes.MaxShortTermClobTxBytes + 1,
			expectedErr:             sdkerrors.ErrTxTooLarge,
		},
		"Accepts a short term tx at the byte limit on initial CheckTx": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder},
			setupMocks:              placeShortTermOrderMocks,
			useWithIsCheckTxContext: true,
			txBytesLen:              clobtypes.MaxShortTermClobTxBytes,
			expectedErr:             nil,
		},
		"Accepts a short term tx just below the byte limit on initial CheckTx": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder},
			setupMocks:              placeShortTermOrderMocks,
			useWithIsCheckTxContext: true,
			txBytesLen:              clobtypes.MaxShortTermClobTxBytes - 1,
			expectedErr:             nil,
		},
		"Accepts an over-the-limit short term tx on ReCheckTx": {
			msgs:                      []sdk.Msg{constants.Msg_PlaceOrder},
			useWithIsRecheckTxContext: true,
			txBytesLen:                clobtypes.MaxShortTermClobTxBytes + 1,
			expectedErr:               nil,
		},
		"Accepts an over-the-limit short term tx on DeliverTx": {
			msgs:        []sdk.Msg{constants.Msg_PlaceOrder},
			txBytesLen:  clobtypes.MaxShortTermClobTxBytes + 1,
			expectedErr: nil,
		},
		"Accepts an over-the-limit stateful tx on initial CheckTx": {
			msgs:                    []sdk.Msg{constants.Msg_PlaceOrder_LongTerm},
			setupMocks:              placeStatefulOrderMocks,
			useWithIsCheckTxContext: true,
			txBytesLen:              clobtypes.MaxShortTermClobTxBytes + 1,
			expectedErr:             nil,
		},
	}

	// Run tests.
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runTestCase(t, tc)
		})
	}
}

func TestClobDecorator_RejectsFeePaddedShortTermTx(t *testing.T) {
	ctx, _, _ := sdktest.NewSdkContextWithMultistore()
	ctx = ctx.WithIsCheckTx(true).WithTxBytes(make([]byte, 512))

	mockClobKeeper := &mocks.ClobKeeper{}
	mockClobKeeper.On("Logger", mock.Anything).Return(log.NewNopLogger()).Maybe()
	mockClobKeeper.On("IsInMemStructuresInitialized").Return(true).Maybe()
	mockSendingKeeper := &mocks.SendingKeeper{}

	antehandler := sdk.ChainAnteDecorators(ante.NewClobDecorator(mockClobKeeper, mockSendingKeeper))

	txConfig := authtx.NewTxConfig(codec.NewProtoCodec(codectypes.NewInterfaceRegistry()), authtx.DefaultSignModes)
	builder := txConfig.NewTxBuilder()
	require.NoError(t, builder.SetMsgs(constants.Msg_PlaceOrder))
	builder.SetFeeAmount(sdk.NewCoins(
		sdk.NewInt64Coin("pad001xxx", 1),
		sdk.NewInt64Coin("pad002xxx", 1),
	))

	// Initial CheckTx rejects short-term tx with > MaxShortTermClobFeeCoins fee coins.
	_, err := antehandler(ctx, builder.GetTx(), false)
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)

	// ReCheckTx and DeliverTx do not enforce this node-local admission bound.
	_, err = antehandler(ctx.WithIsCheckTx(false).WithIsReCheckTx(true), builder.GetTx(), false)
	require.NoError(t, err)
	_, err = antehandler(ctx.WithIsCheckTx(false), builder.GetTx(), false)
	require.NoError(t, err)
}

func TestClobDecorator_MsgCancelOrder(t *testing.T) {
	tests := map[string]TestCase{
		"Successfully cancels a short term order using a single message": {
			msgs: []sdk.Msg{constants.Msg_CancelOrder},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("CancelShortTermOrder",
					ctx,
					clobtypes.NewMsgCancelOrderShortTerm(
						constants.Msg_CancelOrder.OrderId,
						constants.Msg_CancelOrder.GetGoodTilBlock(),
					),
				).Return(nil)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             nil,
		},
		"Successfully cancels a long term order using a single message": {
			msgs: []sdk.Msg{constants.Msg_CancelOrder_LongTerm},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("CancelStatefulOrder",
					ctx,
					clobtypes.NewMsgCancelOrderStateful(
						constants.Msg_CancelOrder_LongTerm.OrderId,
						constants.Msg_CancelOrder_LongTerm.GetGoodTilBlockTime(),
					),
				).Return(nil)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             nil,
		},
		"Successfully cancels a conditional order using a single message": {
			msgs: []sdk.Msg{constants.Msg_CancelOrder_Conditional},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("CancelStatefulOrder",
					ctx,
					clobtypes.NewMsgCancelOrderStateful(
						constants.Msg_CancelOrder_Conditional.OrderId,
						constants.Msg_CancelOrder_Conditional.GetGoodTilBlockTime(),
					),
				).Return(nil)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             nil,
		},
		"CancelShortTermOrder is not called on keeper during deliver": {
			msgs:                    []sdk.Msg{constants.Msg_CancelOrder},
			useWithIsCheckTxContext: false,
			expectedErr:             nil,
		},
		"CancelShortTermOrder is not called on keeper during simulate": {
			msgs:                    []sdk.Msg{constants.Msg_CancelOrder},
			useWithIsCheckTxContext: false,
			isSimulate:              true,
			expectedErr:             nil,
		},
		"CancelShortTermOrder is not called on keeper during re-check": {
			msgs:                      []sdk.Msg{constants.Msg_CancelOrder},
			useWithIsCheckTxContext:   false,
			useWithIsRecheckTxContext: true,
			isSimulate:                false,
			expectedErr:               nil,
		},
		"CancelStatefulOrder is not called on keeper during deliver": {
			msgs:                    []sdk.Msg{constants.Msg_CancelOrder_LongTerm},
			useWithIsCheckTxContext: false,
			expectedErr:             nil,
		},
		"CancelStatefulOrder is not called on keeper during simulate": {
			msgs:                    []sdk.Msg{constants.Msg_CancelOrder_LongTerm},
			useWithIsCheckTxContext: false,
			isSimulate:              true,
			expectedErr:             nil,
		},
		"CancelStatefulOrder is called on keeper during re-check": {
			msgs: []sdk.Msg{constants.Msg_CancelOrder_LongTerm},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("CancelStatefulOrder",
					ctx,
					clobtypes.NewMsgCancelOrderStateful(
						constants.Msg_CancelOrder_LongTerm.OrderId,
						constants.Msg_CancelOrder_LongTerm.GetGoodTilBlockTime(),
					),
				).Return(nil)
			},
			useWithIsCheckTxContext:   false,
			useWithIsRecheckTxContext: true,
			isSimulate:                false,
			expectedErr:               nil,
		},
		"Fails if CancelShortTermOrder returns an error": {
			msgs: []sdk.Msg{constants.Msg_CancelOrder},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("CancelShortTermOrder",
					ctx,
					clobtypes.NewMsgCancelOrderShortTerm(
						constants.Msg_CancelOrder.OrderId,
						constants.Msg_CancelOrder.GetGoodTilBlock(),
					),
				).Return(clobtypes.ErrHeightExceedsGoodTilBlock)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             clobtypes.ErrHeightExceedsGoodTilBlock,
		},
		"Fails if CancelStatefulOrder returns an error": {
			msgs: []sdk.Msg{constants.Msg_CancelOrder_LongTerm},
			setupMocks: func(ctx sdk.Context, mck *mocks.ClobKeeper, sendingmck *mocks.SendingKeeper) {
				mck.On("CancelStatefulOrder",
					ctx,
					clobtypes.NewMsgCancelOrderStateful(
						constants.Msg_CancelOrder_LongTerm.OrderId,
						constants.Msg_CancelOrder_LongTerm.GetGoodTilBlockTime(),
					),
				).Return(clobtypes.ErrGoodTilBlockTimeExceedsStatefulOrderTimeWindow)
			},
			useWithIsCheckTxContext: true,
			expectedErr:             clobtypes.ErrGoodTilBlockTimeExceedsStatefulOrderTimeWindow,
		},
		"Fails if there are multiple off-chain cancels": {
			msgs:                    []sdk.Msg{constants.Msg_CancelOrder, constants.Msg_CancelOrder},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
		"Fails if there are multiple off-chain messages": {
			msgs:                    []sdk.Msg{constants.Msg_CancelOrder, constants.Msg_PlaceOrder},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
		"Fails if there are a mix of off-chain and on-chain messages": {
			msgs:                    []sdk.Msg{constants.Msg_CancelOrder, constants.Msg_Send},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
		"Fails if there are multiple transfer messages": {
			msgs: []sdk.Msg{
				constants.Msg_Transfer, constants.Msg_Transfer, constants.Msg_CancelOrder_LongTerm,
			},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
		"Fails if there are non CLOB, non transfer messages": {
			msgs: []sdk.Msg{
				constants.Msg_Transfer, constants.Msg_Send,
			},
			useWithIsCheckTxContext: true,
			expectedErr:             sdkerrors.ErrInvalidRequest,
		},
	}

	// Run tests.
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runTestCase(t, tc)
		})
	}
}
