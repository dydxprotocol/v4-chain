//go:build recoverylock_test

package app_test

import (
	"testing"
	"time"

	"cosmossdk.io/core/comet"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v8/modules/apps/transfer/types"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/dtypes"
	"github.com/dydxprotocol/v4-chain/protocol/lib"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	govpluskeeper "github.com/dydxprotocol/v4-chain/protocol/x/govplus/keeper"
	govplustypes "github.com/dydxprotocol/v4-chain/protocol/x/govplus/types"
)

func TestRecoveryLockGovplusSlashPayout(t *testing.T) {
	checkRecoveryLockSlashPayout(t, func(
		t *testing.T, app *testapp.TestApp, ctx sdk.Context, source stakingtypes.Validator,
	) {
		t.Helper()
		address, err := source.GetConsAddr()
		require.NoError(t, err)
		msg := &govplustypes.MsgSlashValidator{
			Authority:                attacker.String(),
			ValidatorAddress:         sdk.ConsAddress(address).String(),
			InfractionHeight:         2,
			TokensAtInfractionHeight: dtypes.NewIntFromBigInt(source.Tokens.BigInt()),
			SlashFactor:              sdkmath.LegacyNewDecWithPrec(5, 2),
		}
		server := govpluskeeper.NewMsgServerImpl(app.App.GovPlusKeeper)
		balance := bal(ctx, app, listed)
		before, err := app.App.StakingKeeper.GetDelegation(ctx, listed, sdk.ValAddress(feePayer))
		require.NoError(t, err)
		_, err = server.SlashValidator(ctx, msg)
		require.ErrorContains(t, err, "invalid authority")
		require.Equal(t, balance, bal(ctx, app, listed))
		after, err := app.App.StakingKeeper.GetDelegation(ctx, listed, sdk.ValAddress(feePayer))
		require.NoError(t, err)
		require.Equal(t, before, after)

		msg.Authority = lib.GovModuleAddress.String()
		_, err = server.SlashValidator(ctx, msg)
		require.NoError(t, err)
	})
}

func TestRecoveryLockEvidenceSlashPayout(t *testing.T) {
	checkRecoveryLockSlashPayout(t, func(
		t *testing.T, app *testapp.TestApp, ctx sdk.Context, source stakingtypes.Validator,
	) {
		t.Helper()
		address, err := source.GetConsAddr()
		require.NoError(t, err)
		params, err := app.App.SlashingKeeper.GetParams(ctx)
		require.NoError(t, err)
		params.SlashFractionDoubleSign = sdkmath.LegacyNewDecWithPrec(5, 2)
		require.NoError(t, app.App.SlashingKeeper.SetParams(ctx, params))
		evidence := slashEvidence{
			validator: slashEvidenceValidator{address: address, power: source.ConsensusPower(sdk.DefaultPowerReduction)},
			at:        ctx.BlockTime().Add(-time.Second),
		}
		require.NoError(t, app.App.EvidenceKeeper.BeginBlocker(ctx.WithCometInfo(
			slashBlockInfo{evidence: evidence},
		)))
		require.True(t, app.App.SlashingKeeper.IsTombstoned(ctx, sdk.ConsAddress(address)))
	})
}

func checkRecoveryLockSlashPayout(
	t *testing.T,
	slash func(*testing.T, *testapp.TestApp, sdk.Context, stakingtypes.Validator),
) {
	t.Helper()
	tApp := newLockApp(t, 4, farExpiry)
	ctx := tApp.AdvanceToBlock(2, testapp.AdvanceToBlockOptions{})
	ctx, _ = ctx.WithIsCheckTx(false).CacheContext()
	staking := tApp.App.StakingKeeper
	distr := tApp.App.DistrKeeper
	bank := tApp.App.BankKeeper
	sourceAddress := sdk.ValAddress(listed)
	destAddress := sdk.ValAddress(feePayer)
	_, err := staking.BeginRedelegation(ctx, listed, sourceAddress, destAddress, sdkmath.LegacyNewDec(1_000_000))
	require.NoError(t, err)
	require.NoError(t, distr.SetWithdrawAddr(ctx, listed, unsafeAddr))
	dest, err := staking.GetValidator(ctx, destAddress)
	require.NoError(t, err)
	dest.Commission.Rate = sdkmath.LegacyNewDecWithPrec(1, 1)
	require.NoError(t, staking.SetValidator(ctx, dest))
	reward := sdk.NewCoins(sdk.NewCoin(denom, dest.Tokens))
	require.NoError(t, bank.MintCoins(ctx, ibctransfertypes.ModuleName, reward))
	require.NoError(t, bank.SendCoinsFromModuleToModule(ctx, ibctransfertypes.ModuleName, distrtypes.ModuleName, reward))
	require.NoError(t, distr.AllocateTokensToValidator(ctx, dest, sdk.NewDecCoinsFromCoins(reward...)))

	ctx = ctx.WithBlockHeight(5).WithBlockTime(ctx.BlockTime().Add(time.Second))
	source, err := staking.GetValidator(ctx, sourceAddress)
	require.NoError(t, err)
	before, err := staking.GetDelegation(ctx, listed, destAddress)
	require.NoError(t, err)
	walletBefore := bal(ctx, tApp, listed)
	unsafeBefore := bal(ctx, tApp, unsafeAddr)
	recoveryBefore := bal(ctx, tApp, recovery)
	slash(t, tApp, ctx, source)
	after, err := staking.GetDelegation(ctx, listed, destAddress)
	require.NoError(t, err)
	require.True(t, after.Shares.LT(before.Shares))
	require.True(t, bal(ctx, tApp, listed).GT(walletBefore))
	require.Equal(t, unsafeBefore, bal(ctx, tApp, unsafeAddr))
	require.Equal(t, recoveryBefore, bal(ctx, tApp, recovery))
	require.Equal(t, listed, withdrawAddr(t, ctx, tApp, listed))
}

type slashBlockInfo struct {
	comet.BlockInfo
	evidence slashEvidence
}

func (b slashBlockInfo) GetEvidence() comet.EvidenceList { return b.evidence }

type slashEvidence struct {
	validator slashEvidenceValidator
	at        time.Time
}

func (e slashEvidence) Len() int                    { return 1 }
func (e slashEvidence) Get(int) comet.Evidence      { return e }
func (e slashEvidence) Type() comet.MisbehaviorType { return comet.DuplicateVote }
func (e slashEvidence) Validator() comet.Validator  { return e.validator }
func (e slashEvidence) Height() int64               { return 3 }
func (e slashEvidence) Time() time.Time             { return e.at }
func (e slashEvidence) TotalVotingPower() int64     { return 2 * e.validator.power }

type slashEvidenceValidator struct {
	address []byte
	power   int64
}

func (v slashEvidenceValidator) Address() []byte { return v.address }
func (v slashEvidenceValidator) Power() int64    { return v.power }
