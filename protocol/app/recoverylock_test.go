//go:build recoverylock_test

package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	abcitypes "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/types"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
	ibctransfertypes "github.com/cosmos/ibc-go/v8/modules/apps/transfer/types"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app"
	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
	"github.com/dydxprotocol/v4-chain/protocol/daemons/liquidation/api"
	"github.com/dydxprotocol/v4-chain/protocol/dtypes"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	clobtestutils "github.com/dydxprotocol/v4-chain/protocol/testutil/clob"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	testtx "github.com/dydxprotocol/v4-chain/protocol/testutil/tx"
	testutil "github.com/dydxprotocol/v4-chain/protocol/testutil/util"
	accountplustypes "github.com/dydxprotocol/v4-chain/protocol/x/accountplus/types"
	affiliatestypes "github.com/dydxprotocol/v4-chain/protocol/x/affiliates/types"
	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	feetiertypes "github.com/dydxprotocol/v4-chain/protocol/x/feetiers/types"
	perptypes "github.com/dydxprotocol/v4-chain/protocol/x/perpetuals/types"
	prices "github.com/dydxprotocol/v4-chain/protocol/x/prices/types"
	sendingtypes "github.com/dydxprotocol/v4-chain/protocol/x/sending/types"
	satypes "github.com/dydxprotocol/v4-chain/protocol/x/subaccounts/types"
	vaulttypes "github.com/dydxprotocol/v4-chain/protocol/x/vault/types"
)

// Roles in these tests: Alice is the listed wallet, Carl the recovery
// address, Bob one of the eight fee payers, Dave an unlisted account that
// stands for the attacker.
var (
	listed   = constants.AliceAccAddress
	recovery = constants.CarlAccAddress
	feePayer = constants.BobAccAddress
	attacker = constants.DaveAccAddress
	denom    = constants.TestNativeTokenDenom
)

const farExpiry = int64(4102444800) // 2100-01-01

func lockConfig(t testing.TB, activation, expiry int64, extraListed ...string) (listedFile, paramsJSON []byte) {
	t.Helper()
	wallets := append([]string{listed.String()}, extraListed...)
	listedFile = []byte(strings.Join(wallets, "\n") + "\n")
	payers := []string{feePayer.String()}
	for i := 0; i < 7; i++ {
		digest := sha256.Sum256([]byte(fmt.Sprintf("recoverylock-app-test-payer-%d", i)))
		payers = append(payers, sdk.AccAddress((&secp256k1.PrivKey{Key: digest[:]}).PubKey().Address()).String())
	}
	sum := sha256.Sum256(listedFile)
	paramsJSON, err := json.Marshal(map[string]any{
		"recovery_address":  recovery.String(),
		"fee_payers":        payers,
		"activation_height": activation,
		"expiry_time":       expiry,
		"list_sha256":       fmt.Sprintf("%x", sum),
		"list_count":        len(wallets),
		"test_values":       true,
	})
	require.NoError(t, err)
	return listedFile, paramsJSON
}

func clobGenesis() types.GenesisDoc {
	genesis := testapp.DefaultGenesis()
	testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(gs *satypes.GenesisState) {
		gs.Subaccounts = []satypes.Subaccount{
			constants.Alice_Num0_10_000USD,
			constants.Bob_Num0_10_000USD,
			constants.Dave_Num0_10000USD,
		}
	})
	testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(gs *prices.GenesisState) {
		*gs = constants.TestPricesGenesisState
	})
	testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(gs *perptypes.GenesisState) {
		gs.Params = constants.PerpetualsGenesisParams
		gs.LiquidityTiers = constants.LiquidityTiers
		gs.Perpetuals = []perptypes.Perpetual{constants.BtcUsd_20PercentInitial_10PercentMaintenance}
	})
	testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(gs *clobtypes.GenesisState) {
		gs.ClobPairs = []clobtypes.ClobPair{constants.ClobPair_Btc}
		gs.LiquidationsConfig = clobtypes.LiquidationsConfig_Default
		gs.EquityTierLimitConfig = clobtypes.EquityTierLimitConfiguration{}
	})
	testapp.UpdateGenesisDocWithAppStateForModule(&genesis, func(gs *feetiertypes.GenesisState) {
		gs.Params = constants.PerpetualFeeParamsNoFee
	})
	return genesis
}

// newLockApp builds a test app whose embedded lock configuration is replaced
// for the duration of the test.
func newLockApp(t *testing.T, activation, expiry int64) *testapp.TestApp {
	t.Helper()
	return newLockAppWith(t, activation, expiry, clobGenesis)
}

func newLockAppWith(
	t *testing.T,
	activation, expiry int64,
	genesis func() types.GenesisDoc,
	extraListed ...string,
) *testapp.TestApp {
	t.Helper()
	listedFile, paramsJSON := lockConfig(t, activation, expiry, extraListed...)
	t.Cleanup(recoverylock.UseTestConfig(listedFile, paramsJSON))
	tApp := testapp.NewTestAppBuilder(t).WithGenesisDocFn(genesis).Build()
	require.NotNil(t, tApp.App.RecoveryLock)
	return tApp
}

type txOpts struct {
	msgs    []sdk.Msg
	fee     sdk.Coins
	payer   sdk.AccAddress
	granter sdk.AccAddress
	// rawGranter is written to the fee granter field as is, so it can hold
	// a string that is not an address.
	rawGranter string
	// signers in the order the transaction lists them: message signers
	// first, then the fee payer when it is not a message signer.
	signers []sdk.AccAddress
	ext     *codectypes.Any
	seqs    map[string]uint64
	// keyOf signs for a signer with another account's key (the signer
	// info keeps the signer's own public key).
	keyOf map[string]sdk.AccAddress
}

func privKey(addr sdk.AccAddress) cryptotypes.PrivKey {
	return constants.GetPrivateKeyFromAddress(addr.String())
}

// signedTx signs with SIGN_MODE_DIRECT for every signer, using account
// numbers and sequences from ctx unless overridden.
func signedTx(t testing.TB, ctx sdk.Context, dydx *app.App, o txOpts) []byte {
	t.Helper()
	cfg := dydx.TxConfig()
	b := cfg.NewTxBuilder()
	require.NoError(t, b.SetMsgs(o.msgs...))
	fee := o.fee
	if fee == nil {
		fee = constants.TestFeeCoins_5Cents
	}
	b.SetFeeAmount(fee)
	b.SetGasLimit(1_000_000)
	if o.payer != nil {
		b.SetFeePayer(o.payer)
	}
	if o.granter != nil {
		b.SetFeeGranter(o.granter)
	}
	if o.rawGranter != "" {
		raw, ok := b.(interface{ GetProtoTx() *txtypes.Tx })
		require.True(t, ok)
		raw.GetProtoTx().AuthInfo.Fee.Granter = o.rawGranter
	}
	if o.ext != nil {
		eb, ok := b.(authtx.ExtensionOptionsTxBuilder)
		require.True(t, ok)
		eb.SetNonCriticalExtensionOptions(o.ext)
	}
	sigs := make([]signing.SignatureV2, len(o.signers))
	nums := make([]uint64, len(o.signers))
	for i, s := range o.signers {
		acc := dydx.AccountKeeper.GetAccount(ctx, s)
		require.NotNil(t, acc, "account %s", s)
		seq := acc.GetSequence()
		if v, ok := o.seqs[s.String()]; ok {
			seq = v
		}
		nums[i] = acc.GetAccountNumber()
		sigs[i] = signing.SignatureV2{
			PubKey:   privKey(s).PubKey(),
			Data:     &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT},
			Sequence: seq,
		}
	}
	require.NoError(t, b.SetSignatures(sigs...))
	for i, s := range o.signers {
		data := authsigning.SignerData{
			Address:       s.String(),
			ChainID:       ctx.ChainID(),
			AccountNumber: nums[i],
			Sequence:      sigs[i].Sequence,
			PubKey:        privKey(s).PubKey(),
		}
		bytes, err := authsigning.GetSignBytesAdapter(
			context.Background(), cfg.SignModeHandler(), signing.SignMode_SIGN_MODE_DIRECT, data, b.GetTx())
		require.NoError(t, err)
		key := privKey(s)
		if other, ok := o.keyOf[s.String()]; ok {
			key = privKey(other)
		}
		sig, err := key.Sign(bytes)
		require.NoError(t, err)
		sigs[i].Data.(*signing.SingleSignatureData).Signature = sig
		require.NoError(t, b.SetSignatures(sigs...))
	}
	txBytes, err := cfg.TxEncoder()(b.GetTx())
	require.NoError(t, err)
	return txBytes
}

func checkTx(tApp *testapp.TestApp, tx []byte) abcitypes.ResponseCheckTx {
	return tApp.CheckTx(abcitypes.RequestCheckTx{Tx: tx, Type: abcitypes.CheckTxType_New})
}

func requireLocked(t *testing.T, codespace string, code uint32, log string) {
	t.Helper()
	require.Equal(t, recoverylock.ErrLocked.Codespace(), codespace, log)
	require.Equal(t, recoverylock.ErrLocked.ABCICode(), code, log)
}

// deliverOnly delivers txs in a block at height without CheckTx, as a
// proposer that ignores the mempool rules would, and returns the results.
func deliverOnly(
	t *testing.T,
	tApp *testapp.TestApp,
	height uint32,
	txs ...[]byte,
) (sdk.Context, []*abcitypes.ExecTxResult) {
	t.Helper()
	var results []*abcitypes.ExecTxResult
	ctx := tApp.AdvanceToBlock(height, testapp.AdvanceToBlockOptions{
		DeliverTxsOverride: txs,
		ValidateFinalizeBlock: func(
			_ sdk.Context, _ abcitypes.RequestFinalizeBlock, resp abcitypes.ResponseFinalizeBlock,
		) bool {
			results = resp.TxResults
			return false
		},
	})
	require.Len(t, results, len(txs))
	return ctx, results
}

func coins(n int64) sdk.Coins { return sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewInt(n))) }

func bal(ctx sdk.Context, tApp *testapp.TestApp, a sdk.AccAddress) sdkmath.Int {
	return tApp.App.BankKeeper.GetBalance(ctx, a, denom).Amount
}

func TestRecoveryLockWiring(t *testing.T) {
	tApp := newLockApp(t, 5, farExpiry)
	require.NotNil(t, tApp.App.RecoveryLock)
}

func TestRecoveryLockBankAndFees(t *testing.T) {
	tApp := newLockApp(t, 3, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})

	// Activation is height 3, which is what CheckTx evaluates after block 2.
	send := func(to sdk.AccAddress, amount int64) *banktypes.MsgSend {
		return &banktypes.MsgSend{FromAddress: listed.String(), ToAddress: to.String(), Amount: coins(amount)}
	}

	// To the recovery address with a configured fee payer: allowed.
	tx := signedTx(
		t,
		ctx,
		tApp.App,
		txOpts{msgs: []sdk.Msg{send(recovery, 1000)}, payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}},
	)
	res := checkTx(tApp, tx)
	require.True(t, res.IsOK(), res.Log)
	listedBefore, recoveryBefore := bal(ctx, tApp, listed), bal(ctx, tApp, recovery)
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
	require.Equal(t, listedBefore.SubRaw(1000), bal(ctx, tApp, listed), "the fee must come from the fee payer")
	require.Equal(t, recoveryBefore.AddRaw(1000), bal(ctx, tApp, recovery))

	refused := map[string]txOpts{
		"other destination": {
			msgs:    []sdk.Msg{send(attacker, 1000)},
			payer:   feePayer,
			signers: []sdk.AccAddress{listed, feePayer},
		},
		"no fee payer": {msgs: []sdk.Msg{send(recovery, 1000)}, signers: []sdk.AccAddress{listed}},
		"unlisted payer": {
			msgs:    []sdk.Msg{send(recovery, 1000)},
			payer:   attacker,
			signers: []sdk.AccAddress{listed, attacker},
		},
		"multi send elsewhere": {msgs: []sdk.Msg{&banktypes.MsgMultiSend{
			Inputs: []banktypes.Input{{Address: listed.String(), Coins: coins(2)}},
			Outputs: []banktypes.Output{
				{Address: recovery.String(), Coins: coins(1)},
				{Address: attacker.String(), Coins: coins(1)},
			},
		}}, payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}},
		"listed fee payer for unlisted signer": {msgs: []sdk.Msg{&banktypes.MsgSend{
			FromAddress: attacker.String(), ToAddress: attacker.String(), Amount: coins(1),
		}}, payer: listed, signers: []sdk.AccAddress{attacker, listed}},
		"listed fee granter": {msgs: []sdk.Msg{&banktypes.MsgSend{
			FromAddress: attacker.String(), ToAddress: attacker.String(), Amount: coins(1),
		}}, granter: listed, signers: []sdk.AccAddress{attacker}},
		"fee grant with fee payer": {
			msgs:    []sdk.Msg{send(recovery, 1)},
			payer:   feePayer,
			granter: attacker,
			signers: []sdk.AccAddress{listed, feePayer},
		},
		"smart account authenticator": {
			msgs:    []sdk.Msg{send(recovery, 1)},
			payer:   feePayer,
			signers: []sdk.AccAddress{listed, feePayer},
			ext:     mustAny(t, &accountplustypes.TxExtension{SelectedAuthenticators: []uint64{0}}),
		},
	}
	for _, name := range slices.Sorted(maps.Keys(refused)) {
		o := refused[name]
		t.Run(name, func(t *testing.T) {
			res := checkTx(tApp, signedTx(t, ctx, tApp.App, o))
			require.False(t, res.IsOK(), res.Log)
			requireLocked(t, res.Codespace, res.Code, res.Log)
		})
	}

	// The same refusals hold in DeliverTx, where a proposer could include
	// them without CheckTx. Zero fee cannot pass CheckTx fee checks, so it
	// is only tested here.
	height := uint32(4)
	deliverRefused := map[string]txOpts{
		"other destination": refused["other destination"],
		"no fee payer":      refused["no fee payer"],
		"zero fee": {
			msgs:    []sdk.Msg{send(recovery, 1)},
			fee:     sdk.Coins{},
			payer:   feePayer,
			signers: []sdk.AccAddress{listed, feePayer},
		},
	}
	for _, name := range slices.Sorted(maps.Keys(deliverRefused)) {
		o := deliverRefused[name]
		t.Run("deliver "+name, func(t *testing.T) {
			before := bal(ctx, tApp, listed)
			var results []*abcitypes.ExecTxResult
			ctx, results = deliverOnly(t, tApp, height, signedTx(t, ctx, tApp.App, o))
			height++
			requireLocked(t, results[0].Codespace, results[0].Code, results[0].Log)
			require.Equal(t, before, bal(ctx, tApp, listed))
		})
	}
}

func mustAny(t testing.TB, m proto.Message) *codectypes.Any {
	t.Helper()
	a, err := codectypes.NewAnyWithValue(m)
	require.NoError(t, err)
	return a
}

func TestRecoveryLockBeforeActivationAndAfterExpiry(t *testing.T) {
	expiry := time.Unix(1_000, 0)
	tApp := newLockApp(t, 4, expiry.Unix())
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	toAttacker := &banktypes.MsgSend{FromAddress: listed.String(), ToAddress: attacker.String(), Amount: coins(7)}

	// CheckTx after block 2 evaluates height 3: before activation.
	res := checkTx(
		tApp,
		signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{toAttacker}, signers: []sdk.AccAddress{listed}}),
	)
	require.True(t, res.IsOK(), res.Log)
	before := bal(ctx, tApp, attacker)
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
	require.Equal(t, before.AddRaw(7), bal(ctx, tApp, attacker))

	// CheckTx after block 3 evaluates height 4: active.
	res = checkTx(
		tApp,
		signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{toAttacker}, signers: []sdk.AccAddress{listed}}),
	)
	requireLocked(t, res.Codespace, res.Code, res.Log)

	// A block whose header time is at expiry runs without the lock.
	ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{BlockTime: expiry.Add(-time.Second)})
	_, results := deliverOnly(
		t,
		tApp,
		5,
		signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{toAttacker}, signers: []sdk.AccAddress{listed}}),
	)
	requireLocked(t, results[0].Codespace, results[0].Code, results[0].Log)
	ctx = tApp.AdvanceToBlock(6, testapp.AdvanceToBlockOptions{BlockTime: expiry})
	before = bal(ctx, tApp, attacker)
	ctx, results = deliverOnly(
		t,
		tApp,
		7,
		signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{toAttacker}, signers: []sdk.AccAddress{listed}}),
	)
	require.True(t, results[0].IsOK(), results[0].Log)
	require.Equal(t, before.AddRaw(7), bal(ctx, tApp, attacker))
}

func TestRecoveryLockStakingAndDistribution(t *testing.T) {
	tApp := newLockApp(t, 5, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	vals, err := tApp.App.StakingKeeper.GetAllValidators(ctx)
	require.NoError(t, err)
	val := vals[0].OperatorAddress
	bondDenom, err := tApp.App.StakingKeeper.BondDenom(ctx)
	require.NoError(t, err)
	amount := sdk.NewCoin(bondDenom, sdkmath.NewInt(1_000_000))

	// Before activation the listed wallet delegates and points its withdraw
	// address at the attacker.
	delegate := &stakingtypes.MsgDelegate{DelegatorAddress: listed.String(), ValidatorAddress: val, Amount: amount}
	res := checkTx(
		tApp,
		signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{delegate}, signers: []sdk.AccAddress{listed}}),
	)
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
	setUnsafe := &distrtypes.MsgSetWithdrawAddress{
		DelegatorAddress: listed.String(),
		WithdrawAddress:  attacker.String(),
	}
	res = checkTx(
		tApp,
		signedTx(
			t,
			ctx,
			tApp.App,
			txOpts{msgs: []sdk.Msg{setUnsafe}, payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}},
		),
	)
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})
	w, err := tApp.App.DistrKeeper.GetDelegatorWithdrawAddr(ctx, listed)
	require.NoError(t, err)
	require.Equal(t, attacker, w)

	with := func(msgs ...sdk.Msg) []byte {
		return signedTx(
			t,
			ctx,
			tApp.App,
			txOpts{msgs: msgs, payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}},
		)
	}
	undelegate := &stakingtypes.MsgUndelegate{DelegatorAddress: listed.String(), ValidatorAddress: val, Amount: amount}
	reward := &distrtypes.MsgWithdrawDelegatorReward{DelegatorAddress: listed.String(), ValidatorAddress: val}
	withdrawCases := map[string]sdk.Msg{
		"undelegate with unsafe withdraw address": undelegate,
		"reward with unsafe withdraw address":     reward,
		"delegate": &stakingtypes.MsgDelegate{
			DelegatorAddress: listed.String(),
			ValidatorAddress: val,
			Amount:           amount,
		},
		"redelegate": &stakingtypes.MsgBeginRedelegate{DelegatorAddress: listed.String(), ValidatorSrcAddress: val,
			ValidatorDstAddress: val, Amount: amount},
		"cancel unbonding": &stakingtypes.MsgCancelUnbondingDelegation{DelegatorAddress: listed.String(),
			ValidatorAddress: val, Amount: amount, CreationHeight: 1},
		"withdraw address to attacker": setUnsafe,
		"fund community pool":          &distrtypes.MsgFundCommunityPool{Depositor: listed.String(), Amount: coins(1)},
	}
	for _, name := range slices.Sorted(maps.Keys(withdrawCases)) {
		msg := withdrawCases[name]
		t.Run(name, func(t *testing.T) {
			res := checkTx(tApp, with(msg))
			requireLocked(t, res.Codespace, res.Code, res.Log)
		})
	}

	// The staking bank wrapper refuses the direct delegation debit, which
	// bypasses the send restriction.
	// ctx is the state after block 4; the lock is active from height 5.
	lockCtx, _ := ctx.WithBlockHeight(5).CacheContext()
	_, err = tApp.App.StakingKeeper.Delegate(lockCtx, listed, amount.Amount, stakingtypes.Unbonded, vals[0], true)
	require.ErrorIs(t, err, recoverylock.ErrLocked)

	// The hooks reset an unsafe withdraw address before an automatic payout.
	cached, _ := ctx.WithBlockHeight(5).CacheContext()
	valAddr, err := sdk.ValAddressFromBech32(val)
	require.NoError(t, err)
	require.NoError(
		t,
		recoverylock.StakingHooks{L: tApp.App.RecoveryLock}.BeforeDelegationSharesModified(cached, listed, valAddr),
	)
	w, err = tApp.App.DistrKeeper.GetDelegatorWithdrawAddr(cached, listed)
	require.NoError(t, err)
	require.Equal(t, listed, w)

	// Set the withdraw address to the recovery address, then undelegate
	// and withdraw rewards.
	res = checkTx(
		tApp,
		with(&distrtypes.MsgSetWithdrawAddress{DelegatorAddress: listed.String(), WithdrawAddress: recovery.String()}),
	)
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{})
	res = checkTx(tApp, with(undelegate, reward))
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(6, testapp.AdvanceToBlockOptions{})
	ubd, err := tApp.App.StakingKeeper.GetUnbondingDelegation(ctx, listed, valAddr)
	require.NoError(t, err)
	require.Len(t, ubd.Entries, 1)
}

func TestRecoveryLockSubaccounts(t *testing.T) {
	tApp := newLockApp(t, 3, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	usdc := constants.Usdc.Denom
	with := func(msgs ...sdk.Msg) []byte {
		return signedTx(
			t,
			ctx,
			tApp.App,
			txOpts{msgs: msgs, payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}},
		)
	}
	subaccountCases := map[string]sdk.Msg{
		"withdraw to attacker": &sendingtypes.MsgWithdrawFromSubaccount{Sender: constants.Alice_Num0,
			Recipient: attacker.String(), AssetId: constants.Usdc.Id, Quantums: 1_000_000},
		"transfer to attacker subaccount": &sendingtypes.MsgCreateTransfer{Transfer: &sendingtypes.Transfer{
			Sender: constants.Alice_Num0, Recipient: constants.Dave_Num0, AssetId: constants.Usdc.Id, Amount: 1_000_000}},
		"transfer to recovery subaccount": &sendingtypes.MsgCreateTransfer{Transfer: &sendingtypes.Transfer{
			Sender: constants.Alice_Num0, Recipient: satypes.SubaccountId{Owner: recovery.String()}, AssetId: constants.Usdc.Id,
			Amount: 1_000_000}},
		"deposit": &sendingtypes.MsgDepositToSubaccount{Sender: listed.String(), Recipient: constants.Alice_Num0,
			AssetId: constants.Usdc.Id, Quantums: 1_000_000},
		"megavault deposit": &vaulttypes.MsgDepositToMegavault{SubaccountId: &constants.Alice_Num0,
			QuoteQuantums: dtypes.NewInt(1_000_000)},
		"register affiliate": &affiliatestypes.MsgRegisterAffiliate{
			Referee:   listed.String(),
			Affiliate: attacker.String(),
		},
		"add authenticator": &accountplustypes.MsgAddAuthenticator{Sender: listed.String(),
			AuthenticatorType: "SignatureVerification", Data: privKey(attacker).PubKey().Bytes()},
		"ibc transfer": &ibctransfertypes.MsgTransfer{SourcePort: "transfer", SourceChannel: "channel-0",
			Token: sdk.NewCoin(usdc, sdkmath.NewInt(1)), Sender: listed.String(), Receiver: "noble1x",
			TimeoutTimestamp: 4102444800000000000},
	}
	for _, name := range slices.Sorted(maps.Keys(subaccountCases)) {
		msg := subaccountCases[name]
		t.Run(name, func(t *testing.T) {
			res := checkTx(tApp, with(msg))
			require.False(t, res.IsOK(), res.Log)
			requireLocked(t, res.Codespace, res.Code, res.Log)
		})
	}

	// Withdrawal from the own subaccount to the recovery address is allowed.
	before := tApp.App.BankKeeper.GetBalance(ctx, recovery, usdc).Amount
	res := checkTx(tApp, with(&sendingtypes.MsgWithdrawFromSubaccount{Sender: constants.Alice_Num0,
		Recipient: recovery.String(), AssetId: constants.Usdc.Id, Quantums: 1_000_000}))
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
	require.Equal(t, before.AddRaw(1_000_000), tApp.App.BankKeeper.GetBalance(ctx, recovery, usdc).Amount)

	// The keeper-level guard in front of the vault and the clob decorator.
	guard := recoverylock.Sending{SendingKeeper: tApp.App.SendingKeeper, L: tApp.App.RecoveryLock}
	err := guard.ProcessTransfer(
		ctx,
		&sendingtypes.Transfer{Sender: constants.Alice_Num0, Recipient: constants.Dave_Num0,
			AssetId: constants.Usdc.Id, Amount: 1},
	)
	require.ErrorIs(t, err, recoverylock.ErrLocked)
}

var (
	aliceRestingBuy = clobtypes.Order{
		OrderId: clobtypes.OrderId{SubaccountId: constants.Alice_Num0, ClientId: 7,
			OrderFlags: clobtypes.OrderIdFlags_LongTerm, ClobPairId: 0},
		Side: clobtypes.Order_SIDE_BUY, Quantums: 5, Subticks: 10,
		GoodTilOneof: &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: 100},
	}
	daveSell = clobtypes.Order{
		OrderId: clobtypes.OrderId{SubaccountId: constants.Dave_Num0, ClientId: 8, ClobPairId: 0},
		Side:    clobtypes.Order_SIDE_SELL, Quantums: 5, Subticks: 10,
		GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
	}
)

func placeOrder(t *testing.T, ctx sdk.Context, tApp *testapp.TestApp, order clobtypes.Order) abcitypes.ResponseCheckTx {
	t.Helper()
	txs := testapp.MustMakeCheckTxsWithClobMsg(ctx, tApp.App, *clobtypes.NewMsgPlaceOrder(order))
	require.Len(t, txs, 1)
	return tApp.CheckTx(txs[0])
}

// TestRecoveryLockOrders: order placement by a listed owner is refused, a
// resting order placed before activation is not matched after it and is
// removed through the ordinary removal path, and the same flow without the
// lock (activation far away) fills.
func TestRecoveryLockOrders(t *testing.T) {
	for _, tc := range []struct {
		name       string
		activation int64
		fills      bool
	}{
		{"lock active", 4, false},
		{"lock not yet active", 1000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tApp := newLockApp(t, tc.activation, farExpiry)
			ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
			res := placeOrder(t, ctx, tApp, aliceRestingBuy)
			require.True(t, res.IsOK(), res.Log)
			ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})
			_, found := tApp.App.ClobKeeper.GetLongTermOrderPlacement(ctx, aliceRestingBuy.OrderId)
			require.True(t, found)

			if !tc.fills {
				// New orders by the listed owner are refused.
				short := daveSell
				short.OrderId.SubaccountId = constants.Alice_Num0
				res = placeOrder(t, ctx, tApp, short)
				requireLocked(t, res.Codespace, res.Code, res.Log)
				stateful := aliceRestingBuy
				stateful.OrderId.ClientId = 9
				res = placeOrder(t, ctx, tApp, stateful)
				requireLocked(t, res.Codespace, res.Code, res.Log)
			}

			aliceBefore := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0)
			res = placeOrder(t, ctx, tApp, daveSell)
			require.True(t, res.IsOK(), res.Log)
			tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{})
			ctx = tApp.AdvanceToBlock(6, testapp.AdvanceToBlockOptions{})
			_, filled, _ := tApp.App.ClobKeeper.GetOrderFillAmount(ctx, aliceRestingBuy.OrderId)
			_, found = tApp.App.ClobKeeper.GetLongTermOrderPlacement(ctx, aliceRestingBuy.OrderId)
			aliceAfter := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0)
			if tc.fills {
				require.Len(t, aliceAfter.PerpetualPositions, 1, "the resting order filled")
				require.NotEqual(t, aliceBefore, aliceAfter)
				return
			}
			require.Empty(t, aliceAfter.PerpetualPositions)
			require.Equal(t, satypes.BaseQuantums(0), filled)
			require.False(t, found, "the listed resting order is removed")
			require.Equal(t, aliceBefore, aliceAfter)
		})
	}
}

// closeGenesis: Alice (listed) holds a 1 BTC long, Carl the matching short,
// Dave (unlisted) $100,000 to buy with. No trading fees.
func closeGenesis() types.GenesisDoc {
	g := clobGenesis()
	testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *satypes.GenesisState) {
		gs.Subaccounts = []satypes.Subaccount{
			{
				Id:             &constants.Alice_Num0,
				AssetPositions: testutil.CreateUsdcAssetPositions(big.NewInt(10_000_000_000)),
				PerpetualPositions: []*satypes.PerpetualPosition{
					testutil.CreateSinglePerpetualPosition(0, big.NewInt(100_000_000), big.NewInt(0), big.NewInt(0)),
				},
			},
			constants.Carl_Num0_1BTC_Short_100000USD,
			{Id: &constants.Dave_Num0, AssetPositions: testutil.CreateUsdcAssetPositions(big.NewInt(100_000_000_000))},
		}
	})
	testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *perptypes.GenesisState) {
		gs.Perpetuals = []perptypes.Perpetual{constants.BtcUsd_20PercentInitial_10PercentMaintenance_OpenInterest1}
	})
	return g
}

// aliceClose sells Alice's 1 BTC long as a short-term reduce-only IOC order
// at $50,000.
var aliceClose = clobtypes.Order{
	OrderId:      clobtypes.OrderId{SubaccountId: constants.Alice_Num0, ClientId: 11, ClobPairId: 0},
	Side:         clobtypes.Order_SIDE_SELL,
	Quantums:     100_000_000,
	Subticks:     50_000_000_000,
	GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
	TimeInForce:  clobtypes.Order_TIME_IN_FORCE_IOC,
	ReduceOnly:   true,
}

// TestRecoveryLockClosePosition: with the lock active, the recovery operator
// closes a listed wallet's position with a fee payer co-signed short-term
// reduce-only IOC order against a resting bid of an unlisted account, then
// withdraws the collateral to the recovery address. The same order without
// the fee payer, and co-signed orders that are not close orders, are
// refused.
func TestRecoveryLockClosePosition(t *testing.T) {
	tApp := newLockAppWith(t, 3, farExpiry, closeGenesis)
	ctx := tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
	daveBid := clobtypes.Order{
		OrderId:      clobtypes.OrderId{SubaccountId: constants.Dave_Num0, ClientId: 12, ClobPairId: 0},
		Side:         clobtypes.Order_SIDE_BUY,
		Quantums:     100_000_000,
		Subticks:     50_000_000_000,
		GoodTilOneof: &clobtypes.Order_GoodTilBlock{GoodTilBlock: 20},
	}
	res := placeOrder(t, ctx, tApp, daveBid)
	require.True(t, res.IsOK(), res.Log)

	place := func(order clobtypes.Order, signers ...sdk.AccAddress) abcitypes.ResponseCheckTx {
		o := txOpts{msgs: []sdk.Msg{clobtypes.NewMsgPlaceOrder(order)}, signers: signers}
		if len(signers) > 1 {
			o.payer = feePayer
		}
		return checkTx(tApp, signedTx(t, ctx, tApp.App, o))
	}
	res = place(aliceClose, listed)
	requireLocked(t, res.Codespace, res.Code, res.Log)
	notReduceOnly := aliceClose
	notReduceOnly.ReduceOnly = false
	res = place(notReduceOnly, listed, feePayer)
	requireLocked(t, res.Codespace, res.Code, res.Log)
	resting := aliceClose
	resting.TimeInForce = clobtypes.Order_TIME_IN_FORCE_UNSPECIFIED
	resting.ReduceOnly = false
	res = place(resting, listed, feePayer)
	requireLocked(t, res.Codespace, res.Code, res.Log)

	res = place(aliceClose, listed, feePayer)
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})
	alice := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0)
	require.Empty(t, alice.PerpetualPositions, "the position is closed")
	require.Equal(t, big.NewInt(60_000_000_000), (&alice).GetUsdcPosition())
	dave := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Dave_Num0)
	require.Len(t, dave.PerpetualPositions, 1)

	usdc := constants.Usdc.Denom
	before := tApp.App.BankKeeper.GetBalance(ctx, recovery, usdc).Amount
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{&sendingtypes.MsgWithdrawFromSubaccount{
		Sender: constants.Alice_Num0, Recipient: recovery.String(), AssetId: constants.Usdc.Id,
		Quantums: 60_000_000_000}}, payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}}))
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{})
	require.Equal(
		t,
		before.Add(sdkmath.NewInt(60_000_000_000)),
		tApp.App.BankKeeper.GetBalance(ctx, recovery, usdc).Amount,
	)
	aliceAfter := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0)
	require.Equal(t, 0, (&aliceAfter).GetUsdcPosition().Sign())
}

// TestRecoveryLockCancelOrder: a resting order placed before activation is
// cancelled after it by a fee payer co-signed cancel; the same cancel
// without the fee payer is refused.
func TestRecoveryLockCancelOrder(t *testing.T) {
	tApp := newLockApp(t, 4, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	res := placeOrder(t, ctx, tApp, aliceRestingBuy)
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})
	_, found := tApp.App.ClobKeeper.GetLongTermOrderPlacement(ctx, aliceRestingBuy.OrderId)
	require.True(t, found)

	cancel := clobtypes.NewMsgCancelOrderStateful(aliceRestingBuy.OrderId, 100)
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{cancel}, signers: []sdk.AccAddress{listed}}))
	requireLocked(t, res.Codespace, res.Code, res.Log)
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{cancel}, payer: feePayer,
		signers: []sdk.AccAddress{listed, feePayer}}))
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(5, testapp.AdvanceToBlockOptions{})
	_, found = tApp.App.ClobKeeper.GetLongTermOrderPlacement(ctx, aliceRestingBuy.OrderId)
	require.False(t, found, "the order is cancelled")
}

// TestRecoveryLockProposedClose: a proposer that includes a listed close
// order without the fee payer's signature gets MsgProposedOperations refused
// in DeliverTx (the clob runs the ante handler on every short-term placement
// of the queue) and nothing changes; the same queue with the co-signed
// placement closes the position.
func TestRecoveryLockProposedClose(t *testing.T) {
	for _, coSigned := range []bool{false, true} {
		t.Run(fmt.Sprintf("co-signed %v", coSigned), func(t *testing.T) {
			tApp := newLockAppWith(t, 2, farExpiry, closeGenesis)
			ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
			daveBid := constants.LongTermOrder_Dave_Num0_Id0_Clob0_Buy1BTC_Price50000_GTBT10
			daveBid.GoodTilOneof = &clobtypes.Order_GoodTilBlockTime{GoodTilBlockTime: 100}
			res := placeOrder(t, ctx, tApp, daveBid)
			require.True(t, res.IsOK(), res.Log)
			ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})

			o := txOpts{msgs: []sdk.Msg{clobtypes.NewMsgPlaceOrder(aliceClose)}, signers: []sdk.AccAddress{listed}}
			if coSigned {
				o.payer, o.signers = feePayer, []sdk.AccAddress{listed, feePayer}
			}
			closeTx := signedTx(t, ctx, tApp.App, o)
			ops := testtx.MustGetTxBytes(&clobtypes.MsgProposedOperations{OperationsQueue: []clobtypes.OperationRaw{
				{Operation: &clobtypes.OperationRaw_ShortTermOrderPlacement{ShortTermOrderPlacement: closeTx}},
				clobtestutils.NewMatchOperationRaw(&aliceClose,
					[]clobtypes.MakerFill{{FillAmount: 100_000_000, MakerOrderId: daveBid.OrderId}}),
			}})
			aliceBefore := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0)
			ctx, results := deliverOnly(t, tApp, 4, ops, constants.EmptyMsgAddPremiumVotesTxBytes)
			aliceAfter := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0)
			if coSigned {
				require.True(t, results[0].IsOK(), results[0].Log)
				require.Empty(t, aliceAfter.PerpetualPositions)
				return
			}
			require.True(t, results[0].IsErr(), results[0].Log)
			require.Contains(t, results[0].Log, recoverylock.ErrLocked.Error())
			require.Equal(t, aliceBefore, aliceAfter)
		})
	}
}

// TestRecoveryLockMegavaultWithdraw: a listed wallet's megavault shares are
// redeemed into its own subaccount by a fee payer co-signed withdrawal; the
// same withdrawal without the fee payer is refused.
func TestRecoveryLockMegavaultWithdraw(t *testing.T) {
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
			gs.OwnerShares = []vaulttypes.OwnerShare{{
				Owner:  listed.String(),
				Shares: vaulttypes.NumShares{NumShares: dtypes.NewIntFromUint64(1_000)},
			}}
		})
		return g
	}
	tApp := newLockAppWith(t, 2, farExpiry, genesis)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	withdraw := &vaulttypes.MsgWithdrawFromMegavault{
		SubaccountId:     constants.Alice_Num0,
		Shares:           vaulttypes.NumShares{NumShares: dtypes.NewInt(1_000)},
		MinQuoteQuantums: dtypes.NewInt(1_000_000_000),
	}
	res := checkTx(
		tApp,
		signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{withdraw}, signers: []sdk.AccAddress{listed}}),
	)
	requireLocked(t, res.Codespace, res.Code, res.Log)
	before := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0)
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{withdraw}, payer: feePayer,
		signers: []sdk.AccAddress{listed, feePayer}}))
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
	after := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0)
	require.Equal(
		t,
		new(big.Int).Add((&before).GetUsdcPosition(), big.NewInt(1_000_000_000)),
		(&after).GetUsdcPosition(),
	)
	shares, found := tApp.App.VaultKeeper.GetOwnerShares(ctx, listed.String())
	require.False(t, found && shares.NumShares.BigInt().Sign() != 0, "the shares are redeemed")
}

// TestRecoveryLockProposedMatch: a proposer that includes a match of a listed
// owner's resting order anyway gets MsgProposedOperations refused in
// DeliverTx and nothing changes.
func TestRecoveryLockProposedMatch(t *testing.T) {
	tApp := newLockApp(t, 4, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	res := placeOrder(t, ctx, tApp, aliceRestingBuy)
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})

	daveTx := testapp.MustMakeCheckTxsWithClobMsg(ctx, tApp.App, *clobtypes.NewMsgPlaceOrder(daveSell))[0].Tx
	ops := testtx.MustGetTxBytes(&clobtypes.MsgProposedOperations{OperationsQueue: []clobtypes.OperationRaw{
		{Operation: &clobtypes.OperationRaw_ShortTermOrderPlacement{ShortTermOrderPlacement: daveTx}},
		clobtestutils.NewMatchOperationRaw(
			&daveSell,
			[]clobtypes.MakerFill{{FillAmount: 5, MakerOrderId: aliceRestingBuy.OrderId}},
		),
	}})
	aliceBefore := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0)
	ctx, results := deliverOnly(t, tApp, 5, ops, constants.EmptyMsgAddPremiumVotesTxBytes)
	require.True(t, results[0].IsErr(), results[0].Log)
	require.Contains(t, results[0].Log, "order is locked")
	_, filled, _ := tApp.App.ClobKeeper.GetOrderFillAmount(ctx, aliceRestingBuy.OrderId)
	require.Equal(t, satypes.BaseQuantums(0), filled)
	require.Equal(t, aliceBefore, tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0))
}

// TestRecoveryLockConditionalTaker: a conditional order of the listed owner,
// placed before activation and triggered after it, is refused as a taker and
// removed; without the lock it fills.
func TestRecoveryLockConditionalTaker(t *testing.T) {
	for _, tc := range []struct {
		name       string
		activation int64
		fills      bool
	}{
		{"lock active", 3, false},
		{"lock not yet active", 1000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tApp := newLockApp(t, tc.activation, farExpiry)
			ctx := tApp.InitChain()
			conditional := constants.ConditionalOrder_Alice_Num0_Id0_Clob0_Buy5_Price10_GTBT5_SL_15
			maker := constants.LongTermOrder_Bob_Num0_Id1_Clob0_Sell50_Price10_GTBT15
			txs := [][]byte{constants.ValidEmptyMsgProposedOperationsTxBytes}
			for _, order := range []clobtypes.Order{conditional, maker} {
				checkTxs := testapp.MustMakeCheckTxsWithClobMsg(ctx, tApp.App, *clobtypes.NewMsgPlaceOrder(order))
				res := tApp.CheckTx(checkTxs[0])
				require.True(t, res.IsOK(), res.Log)
				txs = append(txs, checkTxs[0].Tx)
			}
			txs = append(txs, constants.EmptyMsgAddPremiumVotesTxBytes)
			tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{DeliverTxsOverride: txs})

			priceUpdate := testtx.MustGetTxBytes(&prices.MsgUpdateMarketPrices{
				MarketPriceUpdates: []*prices.MsgUpdateMarketPrices_MarketPrice{
					prices.NewMarketPriceUpdate(0, 1_510_000),
				},
			})
			ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{DeliverTxsOverride: [][]byte{
				constants.ValidEmptyMsgProposedOperationsTxBytes, constants.EmptyMsgAddPremiumVotesTxBytes, priceUpdate,
			}})
			require.True(t, tApp.App.ClobKeeper.IsConditionalOrderTriggered(ctx, conditional.OrderId))
			ctx = tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})
			alice := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Alice_Num0)
			_, found := tApp.App.ClobKeeper.GetTriggeredConditionalOrderPlacement(ctx, conditional.OrderId)
			if tc.fills {
				require.Len(t, alice.PerpetualPositions, 1)
				return
			}
			require.Empty(t, alice.PerpetualPositions)
			require.False(t, found, "the listed conditional order is removed")
		})
	}
}

// TestRecoveryLockLiquidationAllowed: a listed subaccount below maintenance
// margin is liquidated exactly as without the lock.
func TestRecoveryLockLiquidationAllowed(t *testing.T) {
	genesis := func() types.GenesisDoc {
		g := clobGenesis()
		testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *satypes.GenesisState) {
			gs.Subaccounts = []satypes.Subaccount{
				constants.Carl_Num0_1BTC_Short_100000USD,
				constants.Dave_Num0_1BTC_Long_49501USD_Short,
			}
		})
		testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *perptypes.GenesisState) {
			gs.Perpetuals = []perptypes.Perpetual{constants.BtcUsd_20PercentInitial_10PercentMaintenance_OpenInterest1}
		})
		return g
	}
	results := map[bool]satypes.Subaccount{}
	for _, active := range []bool{true, false} {
		t.Run(fmt.Sprintf("lock active %v", active), func(t *testing.T) {
			activation := int64(2)
			if !active {
				activation = 1000
			}
			// Dave is the liquidated subaccount and listed in this test.
			tApp := newLockAppWith(t, activation, farExpiry, genesis, attacker.String())
			ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
			before := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Dave_Num0)
			for _, checkTx := range testapp.MustMakeCheckTxsWithClobMsg(ctx, tApp.App,
				*clobtypes.NewMsgPlaceOrder(constants.Order_Carl_Num0_Id0_Clob0_Buy1BTC_Price50000_GTB10)) {
				res := tApp.CheckTx(checkTx)
				require.True(t, res.IsOK(), res.Log)
			}
			_, err := tApp.App.Server.LiquidateSubaccounts(ctx, &api.LiquidateSubaccountsRequest{
				LiquidatableSubaccountIds: []satypes.SubaccountId{constants.Dave_Num0},
			})
			require.NoError(t, err)
			ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{})
			after := tApp.App.SubaccountsKeeper.GetSubaccount(ctx, constants.Dave_Num0)
			require.NotEqual(t, before, after, "the liquidation filled")
			results[active] = after
		})
	}
	require.Equal(t, results[false], results[true])
}

// benchLockConfig lists n generated addresses, active from height 2.
func benchLockConfig(tb testing.TB, n int) (listedFile, paramsJSON []byte) {
	tb.Helper()
	addr := func(seed string) string {
		digest := sha256.Sum256([]byte(seed))
		return sdk.AccAddress(digest[:20]).String()
	}
	wallets := make([]string, n)
	for i := range wallets {
		wallets[i] = addr(fmt.Sprintf("recoverylock-bench-listed-%d", i))
	}
	listedFile = []byte(strings.Join(wallets, "\n") + "\n")
	_, base := lockConfig(tb, 2, farExpiry)
	var p map[string]any
	require.NoError(tb, json.Unmarshal(base, &p))
	p["list_count"] = n
	p["list_sha256"] = fmt.Sprintf("%x", sha256.Sum256(listedFile))
	paramsJSON, err := json.Marshal(p)
	require.NoError(tb, err)
	return listedFile, paramsJSON
}

// BenchmarkRecoveryLockConfig10k measures the startup load and validation of
// a 10,000 address list.
func BenchmarkRecoveryLockConfig10k(b *testing.B) {
	b.Cleanup(recoverylock.UseTestConfig(benchLockConfig(b, 10_000)))
	ac := sdk.GetConfig().GetBech32AccountAddrPrefix()
	codec := addresscodec.NewBech32Codec(ac)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if recoverylock.MustConfig("localnet", codec, app.ModuleAccountAddrs(), nil) == nil {
			b.Fatal("config not set")
		}
	}
}

// BenchmarkRecoveryLockAnte measures the app's full ante handler for an
// ordinary bank send between unlisted accounts and for an unlisted
// short-term order, without the lock (committed placeholder configuration)
// and with an active 10,000 address list.
func BenchmarkRecoveryLockAnte(b *testing.B) {
	for _, bc := range []struct {
		name   string
		listed int
	}{{"not-set", 0}, {"active-10k", 10_000}} {
		b.Run(bc.name, func(b *testing.B) {
			if bc.listed > 0 {
				b.Cleanup(recoverylock.UseTestConfig(benchLockConfig(b, bc.listed)))
			}
			tApp := testapp.NewTestAppBuilder(b).WithGenesisDocFn(clobGenesis).
				WithNonDeterminismChecksEnabled(false).Build()
			require.Equal(b, bc.listed > 0, tApp.App.RecoveryLock != nil)
			ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
			send := &banktypes.MsgSend{FromAddress: feePayer.String(), ToAddress: attacker.String(), Amount: coins(1)}
			txBytes := signedTx(b, ctx, tApp.App, txOpts{msgs: []sdk.Msg{send}, signers: []sdk.AccAddress{feePayer}})
			tx, err := tApp.App.TxConfig().TxDecoder()(txBytes)
			require.NoError(b, err)
			ante := tApp.App.AnteHandler()
			deliver := ctx.WithIsCheckTx(false).WithBlockHeight(3).WithTxBytes(txBytes)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cache, _ := deliver.CacheContext()
				if _, err := ante(cache, tx, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkRecoveryLockOwnerLocked10k measures the check the clob keeper runs
// for each side of every match.
func BenchmarkRecoveryLockOwnerLocked10k(b *testing.B) {
	b.Cleanup(recoverylock.UseTestConfig(benchLockConfig(b, 10_000)))
	tApp := testapp.NewTestAppBuilder(b).WithGenesisDocFn(clobGenesis).WithNonDeterminismChecksEnabled(false).Build()
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{}).WithBlockHeight(3)
	owner := attacker.String()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if tApp.App.RecoveryLock.OwnerLocked(ctx, owner) {
			b.Fatal("unexpected listed owner")
		}
	}
}
