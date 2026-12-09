//go:build recoverylock_test

package app_test

import (
	"bytes"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cometbft/cometbft/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v8/modules/apps/transfer/types"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
	"github.com/dydxprotocol/v4-chain/protocol/lib"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	clobtypes "github.com/dydxprotocol/v4-chain/protocol/x/clob/types"
)

// unsafeAddr is an unlisted address without a key, used as a withdraw
// address that is neither the wallet nor its recovery address.
var unsafeAddr = sdk.AccAddress(bytes.Repeat([]byte{0x42}, 20))

func withdrawAddr(t *testing.T, ctx sdk.Context, tApp *testapp.TestApp, a sdk.AccAddress) sdk.AccAddress {
	t.Helper()
	w, err := tApp.App.DistrKeeper.GetDelegatorWithdrawAddr(ctx, a)
	require.NoError(t, err)
	return w
}

// TestRecoveryLockStakingDistributionKeepers: through the installed staking
// and distribution keepers, while the lock is active: a matured unbonding
// credits the listed wallet; share changes, delegation removal and validator
// removal of a listed delegator or operator with an unsafe withdraw address
// first reset it to the wallet, so rewards and commission land in the wallet;
// an unlisted delegator keeps its payout address; a co-signed commission
// withdrawal pays the recovery address; a valid validator creation and
// direct community pool and validator rewards pool funding by a listed
// wallet are refused at the bank boundary and leave nothing committed.
func TestRecoveryLockStakingDistributionKeepers(t *testing.T) {
	const activation = 4
	genesis := func() types.GenesisDoc {
		g := clobGenesis()
		patchModule(t, &g, "staking", func(m map[string]any) {
			m["params"].(map[string]any)["unbonding_time"] = "10s"
		})
		return g
	}
	// A second listed wallet that is not a validator, for the validator
	// creation case (the keeper is called directly, so no key is needed).
	operator := sdk.AccAddress(bytes.Repeat([]byte{0x61}, 20))
	tApp := newLockAppWith(t, activation, farExpiry, genesis, operator.String())
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	start := tApp.GetHeader().Time
	aliceVal := sdk.ValAddress(listed)
	bobVal := sdk.ValAddress(feePayer)
	stake := bondCoin(t, ctx, tApp, 1_000_000)
	bondDenom := stake.Denom

	// Before activation: Alice delegates to Bob's validator, starts an
	// unbonding from her own validator and points her withdraw address at an
	// unsafe address; Bob points his at the same unsafe address.
	for _, o := range []txOpts{
		{msgs: []sdk.Msg{
			stakingtypes.NewMsgDelegate(listed.String(), bobVal.String(), stake),
			stakingtypes.NewMsgUndelegate(listed.String(), aliceVal.String(), stake),
			distrtypes.NewMsgSetWithdrawAddress(listed, unsafeAddr),
		}, signers: []sdk.AccAddress{listed}},
		{msgs: []sdk.Msg{distrtypes.NewMsgSetWithdrawAddress(feePayer, unsafeAddr)},
			signers: []sdk.AccAddress{feePayer}},
	} {
		res := checkTx(tApp, signedTx(t, ctx, tApp.App, o))
		require.True(t, res.IsOK(), res.Log)
	}
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{BlockTime: start.Add(time.Second)})
	require.Equal(t, unsafeAddr, withdrawAddr(t, ctx, tApp, listed))
	tApp.AdvanceToBlock(activation+2, testapp.AdvanceToBlockOptions{BlockTime: start.Add(5 * time.Second)})

	// The unbonding matures after activation and credits the wallet.
	before := tApp.App.BankKeeper.GetBalance(committed(tApp), listed, bondDenom).Amount
	ctx = tApp.AdvanceToBlock(activation+3, testapp.AdvanceToBlockOptions{BlockTime: start.Add(30 * time.Second)})
	require.True(t, tApp.App.RecoveryLock != nil)
	require.Equal(t, before.Add(stake.Amount), tApp.App.BankKeeper.GetBalance(committed(tApp), listed, bondDenom).Amount)

	// Deliver-mode contexts at the next height, on the committed state, in
	// which the distribution keeper allocates rewards and commission to both
	// validators (funded from an unlisted account).
	deliverCtx := func() sdk.Context {
		c := committed(tApp).WithBlockHeight(int64(activation + 4)).WithBlockTime(start.Add(40 * time.Second))
		cached, _ := c.CacheContext()
		for _, val := range []sdk.ValAddress{aliceVal, bobVal} {
			v, err := tApp.App.StakingKeeper.GetValidator(cached, val)
			require.NoError(t, err)
			// The genesis validators take 100% commission; 10% leaves
			// rewards for delegators.
			v.Commission.Rate = sdkmath.LegacyNewDecWithPrec(1, 1)
			require.NoError(t, tApp.App.StakingKeeper.SetValidator(cached, v))
			// Rewards as large as the validator's tokens, minted by a module
			// with mint permission into the distribution module.
			reward := sdk.NewCoins(sdk.NewCoin(bondDenom, v.Tokens))
			require.NoError(t, tApp.App.BankKeeper.MintCoins(cached, ibctransfertypes.ModuleName, reward))
			require.NoError(t, tApp.App.BankKeeper.SendCoinsFromModuleToModule(cached, ibctransfertypes.ModuleName,
				distrtypes.ModuleName, reward))
			require.NoError(t, tApp.App.DistrKeeper.AllocateTokensToValidator(cached, v, sdk.NewDecCoinsFromCoins(reward...)))
		}
		return cached
	}
	staking := tApp.App.StakingKeeper
	querier := distrkeeper.NewQuerier(tApp.App.DistrKeeper)
	rewards := func(c sdk.Context, del sdk.AccAddress, val sdk.ValAddress) sdk.DecCoins {
		r, err := querier.DelegationRewards(c, &distrtypes.QueryDelegationRewardsRequest{
			DelegatorAddress: del.String(), ValidatorAddress: val.String()})
		require.NoError(t, err)
		return r.Rewards
	}

	// Share change with accrued rewards: the unsafe address is reset first.
	c := deliverCtx()
	require.False(t, rewards(c, listed, bobVal).IsZero(), "rewards accrued")
	unsafeBefore := tApp.App.BankKeeper.GetAllBalances(c, unsafeAddr)
	listedBefore := tApp.App.BankKeeper.GetAllBalances(c, listed)
	_, _, err := staking.Undelegate(c, listed, bobVal, sdkmath.LegacyNewDec(1))
	require.NoError(t, err)
	require.Equal(t, listed, withdrawAddr(t, c, tApp, listed))
	require.Equal(t, unsafeBefore, tApp.App.BankKeeper.GetAllBalances(c, unsafeAddr))
	require.False(t, tApp.App.BankKeeper.GetAllBalances(c, listed).Equal(listedBefore), "rewards paid to the wallet")

	// Delegation removal: all shares at once.
	c = deliverCtx()
	del, err := staking.GetDelegation(c, listed, bobVal)
	require.NoError(t, err)
	_, _, err = staking.Undelegate(c, listed, bobVal, del.Shares)
	require.NoError(t, err)
	_, err = staking.GetDelegation(c, listed, bobVal)
	require.Error(t, err, "the delegation is removed")
	require.Equal(t, listed, withdrawAddr(t, c, tApp, listed))
	require.Equal(t, unsafeBefore, tApp.App.BankKeeper.GetAllBalances(c, unsafeAddr))

	// Validator removal pays the remaining commission to the operator.
	c = deliverCtx()
	commission, err := tApp.App.DistrKeeper.GetValidatorAccumulatedCommission(c, aliceVal)
	require.NoError(t, err)
	require.False(t, commission.Commission.IsZero(), "commission accrued")
	v, err := staking.GetValidator(c, aliceVal)
	require.NoError(t, err)
	cons, err := v.GetConsAddr()
	require.NoError(t, err)
	listedBefore = tApp.App.BankKeeper.GetAllBalances(c, listed)
	require.NoError(t, staking.Hooks().AfterValidatorRemoved(c, cons, aliceVal))
	require.Equal(t, listed, withdrawAddr(t, c, tApp, listed))
	require.Equal(t, unsafeBefore, tApp.App.BankKeeper.GetAllBalances(c, unsafeAddr))
	require.False(t, tApp.App.BankKeeper.GetAllBalances(c, listed).Equal(listedBefore), "commission paid to the wallet")

	// An unlisted delegator keeps its payout address.
	c = deliverCtx()
	unsafeBefore = tApp.App.BankKeeper.GetAllBalances(c, unsafeAddr)
	require.False(t, rewards(c, feePayer, bobVal).IsZero())
	_, _, err = staking.Undelegate(c, feePayer, bobVal, sdkmath.LegacyNewDec(1))
	require.NoError(t, err)
	require.Equal(t, unsafeAddr, withdrawAddr(t, c, tApp, feePayer))
	require.False(t, tApp.App.BankKeeper.GetAllBalances(c, unsafeAddr).Equal(unsafeBefore), "unlisted payout unchanged")

	// Valid validator creation by a listed wallet fails at the staking bank
	// callback; nothing is stored.
	c = deliverCtx()
	require.NoError(t, tApp.App.BankKeeper.SendCoins(c, recovery, operator, sdk.NewCoins(stake)))
	create, err := stakingtypes.NewMsgCreateValidator(sdk.ValAddress(operator).String(),
		ed25519.GenPrivKeyFromSecret([]byte("dave-validator")).PubKey(), stake,
		stakingtypes.NewDescription("dave", "", "", "", ""),
		stakingtypes.NewCommissionRates(sdkmath.LegacyNewDecWithPrec(1, 1), sdkmath.LegacyNewDecWithPrec(2, 1),
			sdkmath.LegacyNewDecWithPrec(1, 2)), sdkmath.OneInt())
	require.NoError(t, err)
	// The handler runs in a transaction cache that is discarded on error.
	txCache, _ := c.CacheContext()
	_, err = stakingkeeper.NewMsgServerImpl(staking).CreateValidator(txCache, create)
	require.ErrorIs(t, err, recoverylock.ErrLocked)
	_, err = staking.GetValidator(c, sdk.ValAddress(operator))
	require.Error(t, err, "no validator committed")
	_, err = staking.GetDelegation(c, operator, sdk.ValAddress(operator))
	require.Error(t, err, "no self-delegation committed")

	// Direct community pool and validator rewards pool funding.
	c = deliverCtx()
	pool, err := tApp.App.DistrKeeper.FeePool.Get(c)
	require.NoError(t, err)
	listedBefore = tApp.App.BankKeeper.GetAllBalances(c, listed)
	require.ErrorIs(t, tApp.App.DistrKeeper.FundCommunityPool(c, coins(1), listed), recoverylock.ErrLocked)
	_, err = distrkeeper.NewMsgServerImpl(tApp.App.DistrKeeper).DepositValidatorRewardsPool(c,
		&distrtypes.MsgDepositValidatorRewardsPool{Depositor: listed.String(), ValidatorAddress: bobVal.String(),
			Amount: coins(1)})
	require.ErrorIs(t, err, recoverylock.ErrLocked)
	after, err := tApp.App.DistrKeeper.FeePool.Get(c)
	require.NoError(t, err)
	require.Equal(t, pool, after)
	require.Equal(t, listedBefore, tApp.App.BankKeeper.GetAllBalances(c, listed))

	// Co-signed commission withdrawal after setting the recovery address:
	// the signed transaction passes the lock, and the handler pays the
	// accrued commission to the recovery address.
	res := checkTx(tApp, signedTx(t, ctx, tApp.App, cosigned(distrtypes.NewMsgSetWithdrawAddress(listed, recovery))))
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(uint32(tApp.GetBlockHeight()+1), testapp.AdvanceToBlockOptions{})
	require.Equal(t, recovery, withdrawAddr(t, ctx, tApp, listed))
	withdrawCommission := distrtypes.NewMsgWithdrawValidatorCommission(aliceVal.String())
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, cosigned(withdrawCommission)))
	require.True(t, res.IsOK(), res.Log)
	c = deliverCtx()
	recoveryBefore := tApp.App.BankKeeper.GetAllBalances(c, recovery)
	_, err = distrkeeper.NewMsgServerImpl(tApp.App.DistrKeeper).WithdrawValidatorCommission(c, withdrawCommission)
	require.NoError(t, err)
	require.False(t, tApp.App.BankKeeper.GetAllBalances(c, recovery).Equal(recoveryBefore), "commission paid")
}

// TestRecoveryLockGovernance: deposits of a listed wallet made before
// activation are refunded when the proposal passes or its deposit period
// ends, burned when it is vetoed, and refunded at cancellation; a listed wallet cannot deposit at
// the keeper; an unlisted proposer's proposal with a listed inner signer is
// refused by governance and stores nothing; a proposal with the governance
// authority executes at EndBlock while the lock is active.
func TestRecoveryLockGovernance(t *testing.T) {
	const activation = 5
	genesis := func() types.GenesisDoc {
		g := clobGenesis()
		testapp.UpdateGenesisDocWithAppStateForModule(&g, func(gs *govv1.GenesisState) {
			period := 20 * time.Second
			gs.Params.VotingPeriod = &period
			gs.Params.MaxDepositPeriod = &period
			gs.Params.ProposalCancelRatio = "0.500000000000000000"
		})
		return g
	}
	tApp := newLockAppWith(t, activation, farExpiry, genesis)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	start := tApp.GetHeader().Time
	minDeposit := govDeposit(t, ctx, tApp)
	half := sdk.NewCoins(sdk.NewCoin(minDeposit[0].Denom, minDeposit[0].Amount.QuoRaw(2)))
	small := sdk.NewCoins(sdk.NewCoin(minDeposit[0].Denom, minDeposit[0].Amount.QuoRaw(4)))
	gov := lib.GovModuleAddress.String()
	payload := &clobtypes.MsgUpdateBlockRateLimitConfiguration{Authority: gov,
		BlockRateLimitConfig: clobtypes.BlockRateLimitConfiguration{
			MaxShortTermOrdersAndCancelsPerNBlocks: []clobtypes.MaxPerNBlocksRateLimit{{NumBlocks: 1, Limit: 7}}}}
	submit := func(proposer sdk.AccAddress, deposit sdk.Coins, msgs ...sdk.Msg) sdk.Msg {
		m, err := govv1.NewMsgSubmitProposal(msgs, deposit, proposer.String(), "", "title", "summary", false)
		require.NoError(t, err)
		return m
	}
	// Before activation: Dave submits proposals 1 (to pass), 2 (to veto)
	// and 3 (to cancel) with half the minimum deposit; Alice adds the other
	// half to 1 and 2 and a small deposit to 3.
	res := checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{submit(attacker, half, payload),
		submit(attacker, half, payload), submit(attacker, half, payload)}, signers: []sdk.AccAddress{attacker}}))
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(3, testapp.AdvanceToBlockOptions{BlockTime: start.Add(time.Second)})
	res = checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{govv1.NewMsgDeposit(listed, 1, half),
		govv1.NewMsgDeposit(listed, 2, half), govv1.NewMsgDeposit(listed, 3, small)}, signers: []sdk.AccAddress{listed}}))
	require.True(t, res.IsOK(), res.Log)
	ctx = tApp.AdvanceToBlock(activation, testapp.AdvanceToBlockOptions{BlockTime: start.Add(2 * time.Second)})
	for id := uint64(1); id <= 2; id++ {
		p, err := tApp.App.GovKeeper.Proposals.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, govv1.StatusVotingPeriod, p.Status)
	}

	// A listed wallet cannot deposit at the keeper.
	cached, _ := ctx.WithIsCheckTx(false).WithBlockHeight(activation + 1).CacheContext()
	listedBalance := tApp.App.BankKeeper.GetAllBalances(cached, listed)
	proposalBefore, err := tApp.App.GovKeeper.Proposals.Get(cached, 3)
	require.NoError(t, err)
	_, err = tApp.App.GovKeeper.AddDeposit(cached, 3, listed, small)
	require.ErrorIs(t, err, recoverylock.ErrLocked)

	require.Equal(t, listedBalance, tApp.App.BankKeeper.GetAllBalances(cached, listed))
	proposalAfter, err := tApp.App.GovKeeper.Proposals.Get(cached, 3)
	require.NoError(t, err)
	require.Equal(t, proposalBefore, proposalAfter)

	// Cancellation settles deposits at the keeper: Alice's is refunded.
	cached, _ = ctx.WithIsCheckTx(false).WithBlockHeight(activation + 1).CacheContext()
	before := tApp.App.BankKeeper.GetBalance(cached, listed, small[0].Denom).Amount
	require.NoError(t, tApp.App.GovKeeper.CancelProposal(cached, 3, attacker.String()))
	require.Equal(t, before.Add(small[0].Amount.QuoRaw(2)), tApp.App.BankKeeper.GetBalance(cached, listed,
		small[0].Denom).Amount, "the uncharged half of the wallet's deposit is refunded")

	// An unlisted proposer with a listed inner signer: refused, no proposal.
	nextID, err := tApp.App.GovKeeper.ProposalID.Peek(ctx)
	require.NoError(t, err)
	bad := signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{submit(attacker, half, &banktypes.MsgSend{
		FromAddress: listed.String(), ToAddress: attacker.String(), Amount: coins(1)})},
		signers: []sdk.AccAddress{attacker}})
	ctx, results := deliverAt(t, tApp, activation+1, start.Add(3*time.Second), bad)
	require.False(t, results[0].IsOK())
	require.NotEqual(t, recoverylock.ErrLocked.Codespace(), results[0].Codespace, results[0].Log)
	after, err := tApp.App.GovKeeper.ProposalID.Peek(ctx)
	require.NoError(t, err)
	require.Equal(t, nextID, after, "no proposal stored")

	// Bob and Carl (unlisted validators) vote; voting ends; 1 passes and
	// executes, 2 is vetoed and its deposits are burned.
	for _, voter := range []sdk.AccAddress{feePayer, recovery} {
		res = checkTx(tApp, signedTx(t, ctx, tApp.App, txOpts{msgs: []sdk.Msg{
			govv1.NewMsgVote(voter, 1, govv1.OptionYes, ""),
			govv1.NewMsgVote(voter, 2, govv1.OptionNoWithVeto, "")}, signers: []sdk.AccAddress{voter}}))
		require.True(t, res.IsOK(), res.Log)
	}
	tApp.AdvanceToBlock(activation+2, testapp.AdvanceToBlockOptions{BlockTime: start.Add(4 * time.Second)})
	balanceBefore := tApp.App.BankKeeper.GetBalance(committed(tApp), listed, half[0].Denom).Amount
	supplyBefore := tApp.App.BankKeeper.GetSupply(committed(tApp), half[0].Denom).Amount
	tApp.AdvanceToBlock(activation+3, testapp.AdvanceToBlockOptions{BlockTime: start.Add(time.Minute)})
	state := committed(tApp)
	p1, err := tApp.App.GovKeeper.Proposals.Get(state, 1)
	require.NoError(t, err)
	require.Equal(t, govv1.StatusPassed, p1.Status, p1.FailedReason)
	require.Equal(t, payload.BlockRateLimitConfig, tApp.App.ClobKeeper.GetBlockRateLimitConfiguration(state))
	p2, err := tApp.App.GovKeeper.Proposals.Get(state, 2)
	require.NoError(t, err)
	require.Equal(t, govv1.StatusRejected, p2.Status)
	require.Equal(t, balanceBefore.Add(half[0].Amount).Add(small[0].Amount),
		tApp.App.BankKeeper.GetBalance(state, listed, half[0].Denom).Amount,
		"the deposits of the passed proposal and of the expired proposal 3 are refunded to the wallet")
	require.Equal(t, supplyBefore.Sub(minDeposit[0].Amount.QuoRaw(2).MulRaw(2)),
		tApp.App.BankKeeper.GetSupply(state, half[0].Denom).Amount, "the vetoed deposits are burned")
}
