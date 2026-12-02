package e2e_test

import (
	"bytes"
	"context"
	"slices"
	"testing"

	sdkmath "cosmossdk.io/math"
	abcitypes "github.com/cometbft/cometbft/abci/types"
	clienttx "github.com/cosmos/cosmos-sdk/client/tx"
	sdktypes "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	"github.com/stretchr/testify/require"
)

// checkTxWithTimeoutHeight returns a CheckTx request for a tx signed by Alice with the given timeout height.
func checkTxWithTimeoutHeight(
	t *testing.T,
	ctx sdktypes.Context,
	tApp *testapp.TestApp,
	timeoutHeight uint64,
	msg sdktypes.Msg,
) abcitypes.RequestCheckTx {
	t.Helper()
	priv := constants.AlicePrivateKey
	account := tApp.App.AccountKeeper.GetAccount(ctx, constants.AliceAccAddress)
	txConfig := tApp.App.TxConfig()

	builder := txConfig.NewTxBuilder()
	require.NoError(t, builder.SetMsgs(msg))
	builder.SetGasLimit(constants.TestGasLimit)
	builder.SetFeeAmount(constants.TestFeeCoins_5Cents)
	builder.SetTimeoutHeight(timeoutHeight)

	sig := signing.SignatureV2{
		PubKey:   priv.PubKey(),
		Data:     &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT},
		Sequence: account.GetSequence(),
	}
	require.NoError(t, builder.SetSignatures(sig))
	sig, err := clienttx.SignWithPrivKey(
		context.Background(),
		signing.SignMode_SIGN_MODE_DIRECT,
		authsigning.SignerData{
			Address:       constants.AliceAccAddress.String(),
			ChainID:       ctx.ChainID(),
			AccountNumber: account.GetAccountNumber(),
			Sequence:      account.GetSequence(),
			PubKey:        priv.PubKey(),
		},
		builder,
		priv,
		txConfig,
		account.GetSequence(),
	)
	require.NoError(t, err)
	require.NoError(t, builder.SetSignatures(sig))

	txBytes, err := txConfig.TxEncoder()(builder.GetTx())
	require.NoError(t, err)
	return abcitypes.RequestCheckTx{Tx: txBytes, Type: abcitypes.CheckTxType_New}
}

func aliceTransfer() sdktypes.Msg {
	return &banktypes.MsgSend{
		FromAddress: constants.AliceAccAddress.String(),
		ToAddress:   constants.BobAccAddress.String(),
		Amount:      sdktypes.NewCoins(sdktypes.NewCoin(constants.Usdc.Denom, sdkmath.NewInt(1))),
	}
}

// CheckTx runs against the last committed height, so the earliest block that can include a tx is the next
// one. A tx whose timeout height equals the last committed height can therefore never execute. It must be
// rejected up front on every ante handler path: PrepareProposal does not rerun the ante handler, so an
// admitted tx would take up space in the next block, fail there and pay no fee.
func TestCheckTx_TimeoutHeightAtLastCommittedHeight(t *testing.T) {
	const committed = uint32(3)

	shortTermOrder := constants.Order_Alice_Num0_Id0_Clob0_Buy5_Price10_GTB20
	shortTermOrder.GoodTilOneof = &clobtypes.Order_GoodTilBlock{GoodTilBlock: committed + 1}
	shortTermOrder = testapp.MustScaleOrder(shortTermOrder, Clob_0)
	longTermOrder := testapp.MustScaleOrder(constants.LongTermOrder_Alice_Num0_Id0_Clob0_Buy5_Price10_GTBT15, Clob_0)

	tests := map[string]sdktypes.Msg{
		"transfer":         aliceTransfer(),
		"long-term order":  clobtypes.NewMsgPlaceOrder(longTermOrder),
		"short-term order": clobtypes.NewMsgPlaceOrder(shortTermOrder),
		"short-term cancel": clobtypes.NewMsgCancelOrderShortTerm(
			shortTermOrder.OrderId,
			committed+1,
		),
	}

	for name, msg := range tests {
		t.Run(name, func(t *testing.T) {
			tApp := testapp.NewTestAppBuilder(t).Build()
			ctx := tApp.AdvanceToBlock(committed, testapp.AdvanceToBlockOptions{})

			expired := tApp.CheckTx(checkTxWithTimeoutHeight(t, ctx, tApp, uint64(committed), msg))
			require.Equal(t, sdkerrors.ErrTxTimeoutHeight.ABCICode(), expired.Code, expired.Log)

			live := tApp.CheckTx(checkTxWithTimeoutHeight(t, ctx, tApp, uint64(committed+1), msg))
			require.True(t, live.IsOK(), live.Log)

			tApp.AdvanceToBlock(committed+1, testapp.AdvanceToBlockOptions{
				ValidateFinalizeBlock: func(
					_ sdktypes.Context,
					_ abcitypes.RequestFinalizeBlock,
					response abcitypes.ResponseFinalizeBlock,
				) bool {
					for _, result := range response.TxResults {
						require.True(t, result.IsOK(), result.Log)
					}
					return false
				},
			})
		})
	}
}

// A tx admitted while it could still execute stays in the mempool if no block includes it. Once its
// timeout height is committed, ReCheckTx must evict it so that it is not proposed afterwards.
func TestReCheckTx_EvictsTxAtTimeoutHeight(t *testing.T) {
	const committed = uint32(3)

	tApp := testapp.NewTestAppBuilder(t).Build()
	ctx := tApp.AdvanceToBlock(committed, testapp.AdvanceToBlockOptions{})

	checkTx := checkTxWithTimeoutHeight(t, ctx, tApp, uint64(committed+1), aliceTransfer())
	resp := tApp.CheckTx(checkTx)
	require.True(t, resp.IsOK(), resp.Log)

	// The proposer of the next block leaves the tx out.
	tApp.AdvanceToBlock(committed+1, testapp.AdvanceToBlockOptions{
		RequestPrepareProposalTxsOverride: [][]byte{},
	})

	tApp.AdvanceToBlock(committed+2, testapp.AdvanceToBlockOptions{
		ValidateRespPrepare: func(_ sdktypes.Context, response abcitypes.ResponsePrepareProposal) bool {
			require.False(t, slices.ContainsFunc(response.Txs, func(tx []byte) bool {
				return bytes.Equal(tx, checkTx.Tx)
			}))
			return false
		},
	})
}
