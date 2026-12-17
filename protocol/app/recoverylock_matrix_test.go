//go:build recoverylock_test

package app_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"cosmossdk.io/x/feegrant"
	abcitypes "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	govbeta "github.com/cosmos/cosmos-sdk/x/gov/types/v1beta1"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v8/modules/apps/transfer/types"
	connectiontypes "github.com/cosmos/ibc-go/v8/modules/core/03-connection/types"
	channeltypes "github.com/cosmos/ibc-go/v8/modules/core/04-channel/types"
	commitmenttypes "github.com/cosmos/ibc-go/v8/modules/core/23-commitment/types"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
	"github.com/dydxprotocol/v4-chain/protocol/dtypes"
	"github.com/dydxprotocol/v4-chain/protocol/lib"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	accountplustypes "github.com/dydxprotocol/v4-chain/protocol/x/accountplus/types"
	affiliatestypes "github.com/dydxprotocol/v4-chain/protocol/x/affiliates/types"
	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
	listingtypes "github.com/dydxprotocol/v4-chain/protocol/x/listing/types"
	sendingtypes "github.com/dydxprotocol/v4-chain/protocol/x/sending/types"
	vaulttypes "github.com/dydxprotocol/v4-chain/protocol/x/vault/types"
)

// lockCase is a transaction with a listed signer. gate is empty when the
// lock refuses it; otherwise the transaction is refused earlier by a native
// check whose error contains gate.
type lockCase struct {
	msgs    []sdk.Msg
	signers []sdk.AccAddress
	gate    string
}

// eitherPrefix marks a gate that runs after the lock in some modes: the
// transaction is refused by the lock or by that native check.
const eitherPrefix = "either: "

func requireRefusedRes(t *testing.T, gate string, recheckMode bool, codespace string, code uint32, log string) {
	t.Helper()
	require.NotZero(t, code, log)
	if gate == "" {
		requireLocked(t, codespace, code, log)
		return
	}
	if (recheckMode || strings.HasPrefix(gate, eitherPrefix)) && codespace == recoverylock.ErrLocked.Codespace() {
		// Recheck skips the message type gate; the lock refuses instead.
		return
	}
	gate = strings.TrimPrefix(gate, eitherPrefix)
	require.NotEqual(t, recoverylock.ErrLocked.Codespace(), codespace, log)
	require.Contains(t, log, gate)
}

func requireRefusedErr(t *testing.T, gate string, err error) {
	t.Helper()
	require.Error(t, err)
	if gate == "" || (strings.HasPrefix(gate, eitherPrefix) && errors.Is(err, recoverylock.ErrLocked)) {
		require.ErrorIs(t, err, recoverylock.ErrLocked)
		return
	}
	gate = strings.TrimPrefix(gate, eitherPrefix)
	require.NotErrorIs(t, err, recoverylock.ErrLocked)
	require.Contains(t, err.Error(), gate)
}

// refusalMatrix runs every case co-signed by the fee payer. ctx is the state
// after block activation-2, so CheckTx evaluates a height before activation:
// every case is admitted (when native checks allow it) to be rechecked after
// activation. After block activation-1 each case is refused in Recheck,
// CheckTx and simulation, and in DeliverTx at the activation height without
// any change of sequences or balances of its signers.
func refusalMatrix(
	t *testing.T,
	tApp *testapp.TestApp,
	ctx sdk.Context,
	activation uint32,
	cases map[string]lockCase,
) sdk.Context {
	t.Helper()
	names := sortedKeys(cases)
	seqs := map[string]uint64{}
	admitted := map[string][]byte{}
	opts := func(c lockCase) txOpts {
		return txOpts{msgs: c.msgs, payer: feePayer, signers: append(append([]sdk.AccAddress{}, c.signers...), feePayer)}
	}
	for _, name := range names {
		o := opts(cases[name])
		o.seqs = map[string]uint64{}
		for _, s := range o.signers {
			if _, ok := seqs[s.String()]; !ok {
				seqs[s.String()] = tApp.App.AccountKeeper.GetAccount(ctx, s).GetSequence()
			}
			o.seqs[s.String()] = seqs[s.String()]
		}
		tx := signedTx(t, ctx, tApp.App, o)
		if admit(tApp, tx).IsOK() {
			admitted[name] = tx
			for _, s := range o.signers {
				seqs[s.String()]++
			}
		}
	}
	ctx = tApp.AdvanceToBlock(activation-1, testapp.AdvanceToBlockOptions{})

	fresh := make([][]byte, 0, len(names))
	involved := map[string]sdk.AccAddress{feePayer.String(): feePayer}
	for _, name := range names {
		c := cases[name]
		for _, s := range c.signers {
			involved[s.String()] = s
		}
		tx := signedTx(t, ctx, tApp.App, opts(c))
		fresh = append(fresh, tx)
		t.Run(name, func(t *testing.T) {
			if b, ok := admitted[name]; ok {
				rec := recheck(tApp, b)
				requireRefusedRes(t, c.gate, true, rec.Codespace, rec.Code, rec.Log)
			} else {
				require.NotEmpty(t, c.gate, "a case without a native gate is admitted before activation")
			}
			res := checkTx(tApp, tx)
			requireRefusedRes(t, c.gate, false, res.Codespace, res.Code, res.Log)
			_, _, err := tApp.App.Simulate(tx)
			requireRefusedErr(t, c.gate, err)
		})
	}
	snapshot := func() string {
		state := committed(tApp)
		var b strings.Builder
		for _, k := range sortedKeys(involved) {
			a := involved[k]
			fmt.Fprintf(&b, "%s seq=%d bal=%s\n", k, tApp.App.AccountKeeper.GetAccount(state, a).GetSequence(),
				tApp.App.BankKeeper.GetAllBalances(state, a))
		}
		return b.String()
	}
	before := snapshot()
	ctx, results := deliverOnly(t, tApp, activation, fresh...)
	for i, name := range names {
		r := results[i]
		t.Run("deliver "+name, func(t *testing.T) {
			requireRefusedRes(t, cases[name].gate, false, r.Codespace, r.Code, r.Log)
		})
	}
	require.Equal(t, before, snapshot(), "refused transactions change no sequence or balance")
	return ctx
}

// controlCase is an unlisted transaction that must keep its native effect
// while the lock is active. observe renders the state the handler changes.
type controlCase struct {
	msgs    []sdk.Msg
	signers []sdk.AccAddress
	observe func(ctx sdk.Context) string
}

// runControls checks every control in simulation and CheckTx and delivers it
// in its own block, starting at height; observe must change.
func runControls(
	t *testing.T,
	tApp *testapp.TestApp,
	ctx sdk.Context,
	height uint32,
	controls map[string]controlCase,
) (sdk.Context, uint32) {
	t.Helper()
	for _, name := range sortedKeys(controls) {
		c := controls[name]
		tx := signedTx(t, ctx, tApp.App, txOpts{msgs: c.msgs, signers: c.signers})
		_, _, err := tApp.App.Simulate(tx)
		require.NoError(t, err, name)
		res := admit(tApp, tx)
		require.True(t, res.IsOK(), "%s: %s", name, res.Log)
		before := c.observe(committed(tApp))
		var results []*abcitypes.ExecTxResult
		ctx, results = deliverOnly(t, tApp, height, tx)
		height++
		require.True(t, results[0].IsOK(), "%s: %s", name, results[0].Log)
		require.NotEqual(t, before, c.observe(committed(tApp)), "%s has its effect", name)
	}
	return ctx, height
}

func validators(t *testing.T, ctx sdk.Context, tApp *testapp.TestApp) []stakingtypes.Validator {
	t.Helper()
	vals, err := tApp.App.StakingKeeper.GetAllValidators(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(vals), 2)
	return vals
}

func bondCoin(t *testing.T, ctx sdk.Context, tApp *testapp.TestApp, n int64) sdk.Coin {
	t.Helper()
	d, err := tApp.App.StakingKeeper.BondDenom(ctx)
	require.NoError(t, err)
	return sdk.NewCoin(d, sdkmath.NewInt(n))
}

func govDeposit(t *testing.T, ctx sdk.Context, tApp *testapp.TestApp) sdk.Coins {
	t.Helper()
	p, err := tApp.App.GovKeeper.Params.Get(ctx)
	require.NoError(t, err)
	return p.MinDeposit
}

// TestRecoveryLockDefaultDenial: signed messages outside the allowlist with a
// listed signer, co-signed by a fee payer, are refused in Recheck (admitted
// before activation), CheckTx, simulation and DeliverTx with no change of
// sequences or balances; unlisted controls of the same kinds keep their
// effect while the lock is active.
func TestRecoveryLockDefaultDenial(t *testing.T) {
	const activation = 4
	tApp := newLockAppWith(t, activation, farExpiry, func() types.GenesisDoc {
		g := clobGenesis()
		withAffiliateTiers(t, &g)
		return g
	})
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	vals := validators(t, ctx, tApp)
	aliceVal := sdk.ValAddress(listed).String()
	var otherVal string
	for _, v := range vals {
		if v.OperatorAddress != aliceVal {
			otherVal = v.OperatorAddress
		}
	}
	require.NotEmpty(t, otherVal)
	stake := bondCoin(t, ctx, tApp, 1_000_000)
	exp := time.Unix(farExpiry, 0)
	grant := func(granter, grantee sdk.AccAddress) sdk.Msg {
		g, err := authz.NewMsgGrant(granter, grantee,
			authz.NewGenericAuthorization(sdk.MsgTypeURL(&banktypes.MsgSend{})), &exp)
		require.NoError(t, err)
		return g
	}
	feeGrant := func(granter, grantee sdk.AccAddress) sdk.Msg {
		g, err := feegrant.NewMsgGrantAllowance(&feegrant.BasicAllowance{}, granter, grantee)
		require.NoError(t, err)
		return g
	}
	description := stakingtypes.NewDescription("v", "", "", "", "")
	commission := stakingtypes.NewCommissionRates(
		sdkmath.LegacyNewDecWithPrec(1, 1), sdkmath.LegacyNewDecWithPrec(2, 1), sdkmath.LegacyNewDecWithPrec(1, 2))
	createValidator := func(operator sdk.AccAddress) sdk.Msg {
		m, err := stakingtypes.NewMsgCreateValidator(sdk.ValAddress(operator).String(),
			ed25519.GenPrivKeyFromSecret([]byte(operator.String())).PubKey(), stake, description, commission,
			sdkmath.OneInt())
		require.NoError(t, err)
		return m
	}
	govAuthority := lib.GovModuleAddress.String()
	submit := func(proposer sdk.AccAddress) sdk.Msg {
		m, err := govv1.NewMsgSubmitProposal(
			[]sdk.Msg{&clobtypes.MsgUpdateBlockRateLimitConfiguration{Authority: govAuthority}},
			govDeposit(t, ctx, tApp), proposer.String(), "", "title", "summary", false)
		require.NoError(t, err)
		return m
	}
	usdc := constants.Usdc.Denom
	ibcTransfer := &ibctransfertypes.MsgTransfer{SourcePort: "transfer", SourceChannel: "channel-0",
		Token: sdk.NewCoin(usdc, sdkmath.NewInt(1)), Sender: listed.String(), Receiver: "noble1x",
		TimeoutTimestamp: 4102444800000000000}
	// The client update is built from its registered type URL, like the
	// heights in revisionHeight.
	var updateClient sdk.Msg
	require.NoError(t, tApp.App.AppCodec().UnmarshalInterfaceJSON([]byte(`{
		"@type": "/ibc.core.client.v1.MsgUpdateClient",
		"client_id": "07-tendermint-0",
		"client_message": {"@type": "/ibc.lightclients.tendermint.v1.Header"},
		"signer": "`+listed.String()+`"}`), &updateClient))
	alice := []sdk.AccAddress{listed}
	cases := map[string]lockCase{
		"create validator": {msgs: []sdk.Msg{createValidator(listed)}, signers: alice},
		"edit validator": {msgs: []sdk.Msg{stakingtypes.NewMsgEditValidator(aliceVal, description, nil, nil)},
			signers: alice},
		"delegate": {msgs: []sdk.Msg{stakingtypes.NewMsgDelegate(listed.String(), otherVal, stake)}, signers: alice},
		"redelegate": {msgs: []sdk.Msg{stakingtypes.NewMsgBeginRedelegate(listed.String(), aliceVal, otherVal,
			stake)}, signers: alice},
		"cancel unbonding": {msgs: []sdk.Msg{stakingtypes.NewMsgCancelUnbondingDelegation(listed.String(), aliceVal,
			1, stake)}, signers: alice},
		"withdraw address elsewhere": {msgs: []sdk.Msg{distrtypes.NewMsgSetWithdrawAddress(listed, attacker)},
			signers: alice},
		"fund community pool": {msgs: []sdk.Msg{distrtypes.NewMsgFundCommunityPool(coins(1), listed.String())},
			signers: alice},
		"deposit validator rewards pool": {msgs: []sdk.Msg{&distrtypes.MsgDepositValidatorRewardsPool{
			Depositor: listed.String(), ValidatorAddress: otherVal, Amount: coins(1)}}, signers: alice},
		"authz grant": {msgs: []sdk.Msg{grant(listed, attacker)}, signers: alice},
		"authz revoke": {msgs: []sdk.Msg{&authz.MsgRevoke{Granter: listed.String(), Grantee: attacker.String(),
			MsgTypeUrl: sdk.MsgTypeURL(&banktypes.MsgSend{})}}, signers: alice},
		"feegrant grant": {msgs: []sdk.Msg{feeGrant(listed, attacker)}, signers: alice},
		"feegrant revoke": {msgs: []sdk.Msg{&feegrant.MsgRevokeAllowance{Granter: listed.String(),
			Grantee: attacker.String()}}, signers: alice},
		"feegrant prune": {msgs: []sdk.Msg{&feegrant.MsgPruneAllowances{Pruner: listed.String()}}, signers: alice},
		"gov submit":     {msgs: []sdk.Msg{submit(listed)}, signers: alice},
		"gov deposit":    {msgs: []sdk.Msg{govv1.NewMsgDeposit(listed, 1, coins(1))}, signers: alice},
		"gov vote":       {msgs: []sdk.Msg{govv1.NewMsgVote(listed, 1, govv1.OptionYes, "")}, signers: alice},
		"gov weighted vote": {msgs: []sdk.Msg{govv1.NewMsgVoteWeighted(listed, 1,
			govv1.NewNonSplitVoteOption(govv1.OptionYes), "")}, signers: alice},
		"gov v1beta1 deposit": {msgs: []sdk.Msg{govbeta.NewMsgDeposit(listed, 1, coins(1))}, signers: alice},
		"gov v1beta1 vote":    {msgs: []sdk.Msg{govbeta.NewMsgVote(listed, 1, govbeta.OptionYes)}, signers: alice},
		"gov v1beta1 weighted vote": {msgs: []sdk.Msg{govbeta.NewMsgVoteWeighted(listed, 1,
			govbeta.NewNonSplitVoteOption(govbeta.OptionYes))}, signers: alice},
		"gov v1beta1 submit": {msgs: []sdk.Msg{func() sdk.Msg {
			m, err := govbeta.NewMsgSubmitProposal(govbeta.NewTextProposal("t", "d"), coins(1), listed)
			require.NoError(t, err)
			return m
		}()}, signers: alice, gate: "unsupported msg"},
		"ibc transfer": {msgs: []sdk.Msg{ibcTransfer}, signers: alice},
		"ibc update client": {msgs: []sdk.Msg{updateClient}, signers: alice,
			gate: eitherPrefix + "invalid client header"},
		"ibc connection open init": {msgs: []sdk.Msg{connectiontypes.NewMsgConnectionOpenInit("07-tendermint-0",
			"07-tendermint-0", commitmenttypes.NewMerklePrefix([]byte("ibc")), connectiontypes.DefaultIBCVersion, 0,
			listed.String())}, signers: alice},
		"ibc channel open init": {msgs: []sdk.Msg{channeltypes.NewMsgChannelOpenInit("transfer", "ics20-1",
			channeltypes.UNORDERED, []string{"connection-0"}, "transfer", listed.String())}, signers: alice},
		"ibc recv packet": {msgs: []sdk.Msg{channeltypes.NewMsgRecvPacket(channeltypes.NewPacket([]byte("{}"), 1,
			"transfer", "channel-0", "transfer", "channel-0", revisionHeight(100).TimeoutHeight, 0),
			[]byte("proof"), proofHeight, listed.String())}, signers: alice},
		"vault default quoting params": {msgs: []sdk.Msg{&vaulttypes.MsgUpdateDefaultQuotingParams{
			Authority: listed.String(), DefaultQuotingParams: vaulttypes.DefaultQuotingParams()}}, signers: alice},
		"vault set params": {msgs: []sdk.Msg{&vaulttypes.MsgSetVaultParams{Authority: listed.String(),
			VaultId: constants.Vault_Clob0, VaultParams: constants.VaultParams}}, signers: alice},
		"vault allocate": {msgs: []sdk.Msg{&vaulttypes.MsgAllocateToVault{Authority: listed.String(),
			VaultId: constants.Vault_Clob0, QuoteQuantums: dtypes.NewInt(1)}}, signers: alice},
		"vault retrieve": {msgs: []sdk.Msg{&vaulttypes.MsgRetrieveFromVault{Authority: listed.String(),
			VaultId: constants.Vault_Clob0, QuoteQuantums: dtypes.NewInt(1)}}, signers: alice},
		"market listing": {msgs: []sdk.Msg{&listingtypes.MsgCreateMarketPermissionless{Ticker: "TEST-USD",
			SubaccountId: &constants.Alice_Num0}}, signers: alice},
		"register affiliate": {msgs: []sdk.Msg{&affiliatestypes.MsgRegisterAffiliate{Referee: listed.String(),
			Affiliate: attacker.String()}}, signers: alice},
		"add authenticator": {msgs: []sdk.Msg{&accountplustypes.MsgAddAuthenticator{Sender: listed.String(),
			AuthenticatorType: "SignatureVerification", Data: privKey(attacker).PubKey().Bytes()}}, signers: alice},
		"remove authenticator": {msgs: []sdk.Msg{&accountplustypes.MsgRemoveAuthenticator{Sender: listed.String(),
			Id: 0}}, signers: alice},
	}
	ctx = refusalMatrix(t, tApp, ctx, activation, cases)

	// Unlisted controls while the lock is active.
	balance := func(a sdk.AccAddress) func(sdk.Context) string {
		return func(c sdk.Context) string { return tApp.App.BankKeeper.GetAllBalances(c, a).String() }
	}
	dave := []sdk.AccAddress{attacker}
	controls := map[string]controlCase{
		"delegate": {msgs: []sdk.Msg{stakingtypes.NewMsgDelegate(attacker.String(), otherVal, stake)}, signers: dave,
			observe: balance(attacker)},
		"withdraw address": {msgs: []sdk.Msg{distrtypes.NewMsgSetWithdrawAddress(attacker, recovery)}, signers: dave,
			observe: func(c sdk.Context) string {
				w, err := tApp.App.DistrKeeper.GetDelegatorWithdrawAddr(c, attacker)
				require.NoError(t, err)
				return w.String()
			}},
		"fund community pool": {msgs: []sdk.Msg{distrtypes.NewMsgFundCommunityPool(coins(1), attacker.String())},
			signers: dave, observe: balance(attacker)},
		"deposit validator rewards pool": {msgs: []sdk.Msg{&distrtypes.MsgDepositValidatorRewardsPool{
			Depositor: attacker.String(), ValidatorAddress: otherVal, Amount: coins(1)}}, signers: dave,
			observe: balance(attacker)},
		"authz grant": {msgs: []sdk.Msg{grant(attacker, recovery)}, signers: dave, observe: func(c sdk.Context) string {
			a, _ := tApp.App.AuthzKeeper.GetAuthorization(c, recovery, attacker, sdk.MsgTypeURL(&banktypes.MsgSend{}))
			return fmt.Sprint(a != nil)
		}},
		"feegrant grant": {msgs: []sdk.Msg{feeGrant(attacker, recovery)}, signers: dave,
			observe: func(c sdk.Context) string {
				a, _ := tApp.App.FeeGrantKeeper.GetAllowance(c, attacker, recovery)
				return fmt.Sprint(a != nil)
			}},
		"gov submit": {msgs: []sdk.Msg{submit(attacker)}, signers: dave, observe: balance(attacker)},
		"register affiliate": {msgs: []sdk.Msg{&affiliatestypes.MsgRegisterAffiliate{Referee: attacker.String(),
			Affiliate: recovery.String()}}, signers: dave, observe: func(c sdk.Context) string {
			a, found := tApp.App.AffiliatesKeeper.GetReferredBy(c, attacker.String())
			return fmt.Sprint(a, found)
		}},
		"add authenticator": {msgs: []sdk.Msg{&accountplustypes.MsgAddAuthenticator{Sender: attacker.String(),
			AuthenticatorType: "SignatureVerification", Data: privKey(attacker).PubKey().Bytes()}}, signers: dave,
			observe: func(c sdk.Context) string {
				a, err := tApp.App.AccountPlusKeeper.GetAuthenticatorDataForAccount(c, attacker)
				require.NoError(t, err)
				return fmt.Sprint(len(a))
			}},
		"edit validator": {msgs: []sdk.Msg{stakingtypes.NewMsgEditValidator(otherVal,
			stakingtypes.NewDescription("edited", "", "", "", ""), nil, nil)},
			signers: []sdk.AccAddress{sdk.AccAddress(mustValAddr(t, otherVal))},
			observe: func(c sdk.Context) string {
				v, err := tApp.App.StakingKeeper.GetValidator(c, mustValAddr(t, otherVal))
				require.NoError(t, err)
				return v.Description.Moniker
			}},
	}
	runControls(t, tApp, ctx, activation+1, controls)
}

func mustValAddr(t *testing.T, s string) sdk.ValAddress {
	t.Helper()
	v, err := sdk.ValAddressFromBech32(s)
	require.NoError(t, err)
	return v
}

// TestRecoveryLockRegisteredMessageGates: messages that only the protocol or
// governance may send are refused as external transactions by the app's
// message type gate for every signer, before the lock, in CheckTx, simulation
// and DeliverTx. Their installed handlers keep working for the governance
// authority while the lock is active and refuse a wrong authority. The vault
// messages that the app does not support have no handler.
func TestRecoveryLockRegisteredMessageGates(t *testing.T) {
	tApp := newLockApp(t, 2, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	gov := lib.GovModuleAddress.String()
	internal := func(authority string) map[string]sdk.Msg {
		return map[string]sdk.Msg{
			"clob create pair": &clobtypes.MsgCreateClobPair{Authority: authority, ClobPair: constants.ClobPair_Eth},
			"clob update pair": &clobtypes.MsgUpdateClobPair{Authority: authority, ClobPair: constants.ClobPair_Btc},
			"equity tiers": &clobtypes.MsgUpdateEquityTierLimitConfiguration{Authority: authority,
				EquityTierLimitConfig: clobtypes.EquityTierLimitConfiguration{}},
			"block rate limit": &clobtypes.MsgUpdateBlockRateLimitConfiguration{Authority: authority},
			"liquidations config": &clobtypes.MsgUpdateLiquidationsConfig{Authority: authority,
				LiquidationsConfig: clobtypes.LiquidationsConfig_Default},
			"send from module": &sendingtypes.MsgSendFromModuleToAccount{Authority: authority,
				SenderModuleName: "community_treasury", Recipient: recovery.String(),
				Coin: sdk.NewCoin(denom, sdkmath.NewInt(1))},
			"vault operator params": &vaulttypes.MsgUpdateOperatorParams{Authority: authority,
				Params: vaulttypes.OperatorParams{Operator: gov,
					Metadata: vaulttypes.OperatorMetadata{Name: "Governance", Description: "Governance Module Account"}}},
			"vault unlock shares": &vaulttypes.MsgUnlockShares{Authority: authority, OwnerAddress: listed.String()},
			"affiliate tiers": &affiliatestypes.MsgUpdateAffiliateTiers{Authority: authority,
				Tiers: affiliatestypes.DefaultAffiliateTiers},
			"affiliate whitelist": &affiliatestypes.MsgUpdateAffiliateWhitelist{Authority: authority},
			"affiliate parameters": &affiliatestypes.MsgUpdateAffiliateParameters{Authority: authority,
				AffiliateParameters: affiliatestypes.DefaultAffiliateParameters},
			"affiliate overrides":      &affiliatestypes.MsgUpdateAffiliateOverrides{Authority: authority},
			"accountplus active state": &accountplustypes.MsgSetActiveState{Authority: authority, Active: true},
		}
	}
	// Fresh external transactions are refused by the gate for a listed and
	// an unlisted signer alike, before the lock.
	for _, signer := range []sdk.AccAddress{listed, attacker} {
		msgs := internal(signer.String())
		for _, name := range sortedKeys(msgs) {
			msg := msgs[name]
			tx := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{msg}, payer: feePayer,
				signers: []sdk.AccAddress{signer, feePayer}})
			res := checkTx(tApp, tx)
			requireRefusedRes(t, "internal msg", false, res.Codespace, res.Code, name+": "+res.Log)
			_, _, err := tApp.App.Simulate(tx)
			requireRefusedErr(t, "internal msg", err)
		}
	}
	listedTxs := [][]byte{}
	for _, name := range sortedKeys(internal(listed.String())) {
		listedTxs = append(listedTxs, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{internal(listed.String())[name]},
			payer: feePayer, signers: []sdk.AccAddress{listed, feePayer}}))
	}
	ctx, results := deliverOnly(t, tApp, 3, listedTxs...)
	for i, r := range results {
		requireRefusedRes(t, "internal msg", false, r.Codespace, r.Code, fmt.Sprint(i, r.Log))
	}

	// The installed handlers: the governance authority succeeds (or meets the
	// handler's own state checks), a listed wrong authority is refused.
	router := tApp.App.MsgServiceRouter()
	listedMsgs := internal(listed.String())
	for _, name := range sortedKeys(listedMsgs) {
		msg := listedMsgs[name]
		handler := router.Handler(msg)
		require.NotNil(t, handler, name)
		cached, _ := ctx.CacheContext()
		_, err := handler(cached, msg)
		require.Error(t, err, name)
		require.NotErrorIs(t, err, recoverylock.ErrLocked, name)
	}
	govMsgs := internal(gov)
	for _, name := range sortedKeys(govMsgs) {
		msg := govMsgs[name]
		handler := router.Handler(msg)
		cached, _ := ctx.CacheContext()
		_, err := handler(cached, msg)
		switch name {
		case "clob create pair", "send from module", "vault unlock shares":
			// Native state checks of these handlers (existing pair, empty
			// module balance, no locked shares); never the lock.
			if err != nil {
				require.NotErrorIs(t, err, recoverylock.ErrLocked, name)
			}
		default:
			require.NoError(t, err, name)
		}
	}
	//nolint:staticcheck // deprecated messages without a handler
	for _, msg := range []sdk.Msg{&vaulttypes.MsgUpdateParams{Authority: gov},
		&vaulttypes.MsgSetVaultQuotingParams{Authority: gov}} {
		require.Nil(t, router.Handler(msg), sdk.MsgTypeURL(msg))
		tx := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{msg}, signers: []sdk.AccAddress{attacker}})
		res := checkTx(tApp, tx)
		require.False(t, res.IsOK())
		require.NotEqual(t, recoverylock.ErrLocked.Codespace(), res.Codespace, res.Log)
	}
}

// TestRecoveryLockBankPaths: the bank keeper with the installed restriction
// refuses coins leaving a listed account except to the recovery address
// (including each output of InputOutputCoins and account to module sends);
// credits to a listed account and module to module sends pass. Signed bank
// routes: an allowed send with an invalid fee payer signature fails the
// native signature check in CheckTx and DeliverTx, a transaction that only
// credits a listed account and an unlisted baseline pass in every mode.
func TestRecoveryLockBankPaths(t *testing.T) {
	tApp := newLockApp(t, 2, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	bank := tApp.App.BankKeeper

	cached, _ := ctx.CacheContext()
	listedBalance := bal(cached, tApp, listed)
	recoveryBalance := bal(cached, tApp, recovery)
	err := bank.InputOutputCoins(cached, banktypes.Input{Address: listed.String(), Coins: coins(2)},
		[]banktypes.Output{{Address: recovery.String(), Coins: coins(1)}, {Address: attacker.String(), Coins: coins(1)}})
	require.ErrorIs(t, err, recoverylock.ErrLocked)
	require.Equal(t, listedBalance, bal(cached, tApp, listed))
	require.Equal(t, recoveryBalance, bal(cached, tApp, recovery))

	cached, _ = ctx.CacheContext()
	before := bal(cached, tApp, recovery)
	require.NoError(t, bank.InputOutputCoins(cached, banktypes.Input{Address: listed.String(), Coins: coins(2)},
		[]banktypes.Output{{Address: recovery.String(), Coins: coins(2)}}))
	require.Equal(t, before.AddRaw(2), bal(cached, tApp, recovery))

	cached, _ = ctx.CacheContext()
	listedBalance = bal(cached, tApp, listed)
	require.ErrorIs(t, bank.SendCoinsFromAccountToModule(cached, listed, distrtypes.ModuleName, coins(1)),
		recoverylock.ErrLocked)
	require.Equal(t, listedBalance, bal(cached, tApp, listed))
	cached, _ = ctx.CacheContext()
	before = bal(cached, tApp, listed)
	require.NoError(t, bank.SendCoinsFromAccountToModule(cached, attacker, distrtypes.ModuleName, coins(5)))
	require.NoError(t, bank.SendCoinsFromModuleToAccount(cached, distrtypes.ModuleName, listed, coins(3)))
	require.Equal(t, before.AddRaw(3), bal(cached, tApp, listed), "credits to a listed account pass")
	require.NoError(t, bank.SendCoinsFromModuleToModule(cached, distrtypes.ModuleName, govtypes.ModuleName, coins(2)))

	send := func(from, to sdk.AccAddress, n int64) *banktypes.MsgSend {
		return &banktypes.MsgSend{FromAddress: from.String(), ToAddress: to.String(), Amount: coins(n)}
	}
	// An invalid fee payer signature: the fee payer field names the fee
	// payer, the signature is made with another key.
	cached, _ = ctx.CacheContext()
	listedBalance = bal(cached, tApp, listed)
	recoveryBalance = bal(cached, tApp, recovery)
	router := tApp.App.MsgServiceRouter()
	for _, msg := range []sdk.Msg{
		send(listed, attacker, 1),
		&banktypes.MsgMultiSend{
			Inputs: []banktypes.Input{{Address: listed.String(), Coins: coins(2)}},
			Outputs: []banktypes.Output{
				{Address: recovery.String(), Coins: coins(1)},
				{Address: attacker.String(), Coins: coins(1)},
			},
		},
	} {
		_, err := router.Handler(msg)(cached, msg)
		require.ErrorIs(t, err, recoverylock.ErrLocked)
		require.Equal(t, listedBalance, bal(cached, tApp, listed))
		require.Equal(t, recoveryBalance, bal(cached, tApp, recovery))
	}
	badSig := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{send(listed, recovery, 1)}, payer: feePayer,
		signers: []sdk.AccAddress{listed, feePayer}, keyOf: map[string]sdk.AccAddress{feePayer.String(): attacker}})
	res := checkTx(tApp, badSig)
	require.False(t, res.IsOK())
	require.NotEqual(t, recoverylock.ErrLocked.Codespace(), res.Codespace, res.Log)
	require.Contains(t, res.Log, "signature verification failed")

	recipientOnly := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{send(attacker, listed, 3),
		send(attacker, attacker, 1)}, signers: []sdk.AccAddress{attacker}})
	_, _, err = tApp.App.Simulate(recipientOnly)
	require.NoError(t, err)
	require.True(t, admit(tApp, recipientOnly).IsOK())
	listedBefore := bal(committed(tApp), tApp, listed)
	ctx, results := deliverOnly(t, tApp, 3, badSig, recipientOnly)
	require.False(t, results[0].IsOK())
	require.NotEqual(t, recoverylock.ErrLocked.Codespace(), results[0].Codespace, results[0].Log)
	require.True(t, results[1].IsOK(), results[1].Log)
	require.Equal(t, listedBefore.AddRaw(3), bal(committed(tApp), tApp, listed))

	baseline := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{send(attacker, recovery, 1)},
		signers: []sdk.AccAddress{attacker}})
	_, _, err = tApp.App.Simulate(baseline)
	require.NoError(t, err)
	require.True(t, admit(tApp, baseline).IsOK())
	tApp.AdvanceToBlock(4, testapp.AdvanceToBlockOptions{})
	rec := recheck(tApp, baseline)
	require.True(t, rec.IsOK(), rec.Log)
	_, results = deliverOnly(t, tApp, 5, baseline)
	require.True(t, results[0].IsOK(), results[0].Log)
}
