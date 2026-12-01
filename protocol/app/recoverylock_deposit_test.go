//go:build recoverylock_test

package app_test

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	assettypes "github.com/dydxprotocol/v4-chain/protocol/x/assets/types"
)

func TestRecoveryLockSubaccountDepositKeeper(t *testing.T) {
	const activation = 4
	tApp := newLockApp(t, activation, farExpiry)
	ctx := tApp.AdvanceToBlock(activation+1, testapp.AdvanceToBlockOptions{})
	ctx, _ = ctx.CacheContext()

	asset := assettypes.AssetUsdc
	quantums := big.NewInt(1_000_000)
	id := constants.Alice_Num0
	bank := tApp.App.BankKeeper
	subaccounts := tApp.App.SubaccountsKeeper

	listedBefore := bank.GetBalance(ctx, listed, asset.Denom)
	funderBefore := bank.GetBalance(ctx, feePayer, asset.Denom)
	subBefore := subaccounts.GetSubaccount(ctx, id)
	pool, err := subaccounts.GetCollateralPoolForSubaccount(ctx, id)
	require.NoError(t, err)
	poolBefore := bank.GetBalance(ctx, pool, asset.Denom)
	_, coin, err := tApp.App.AssetsKeeper.ConvertAssetToCoin(ctx, asset.Id, quantums)
	require.NoError(t, err)
	require.True(t, listedBefore.IsGTE(coin))
	require.True(t, funderBefore.IsGTE(coin))

	err = subaccounts.DepositFundsFromAccountToSubaccount(ctx, listed, id, asset.Id, quantums)
	require.ErrorIs(t, err, recoverylock.ErrLocked)
	require.Equal(t, listedBefore, bank.GetBalance(ctx, listed, asset.Denom))
	require.Equal(t, poolBefore, bank.GetBalance(ctx, pool, asset.Denom))
	require.Equal(t, subBefore, subaccounts.GetSubaccount(ctx, id))

	require.NoError(t, subaccounts.DepositFundsFromAccountToSubaccount(ctx, feePayer, id, asset.Id, quantums))
	require.Equal(t, funderBefore.Sub(coin), bank.GetBalance(ctx, feePayer, asset.Denom))
	require.Equal(t, poolBefore.Add(coin), bank.GetBalance(ctx, pool, asset.Denom))
	subAfter := subaccounts.GetSubaccount(ctx, id)
	require.Equal(t, new(big.Int).Add(subBefore.GetUsdcPosition(), quantums), subAfter.GetUsdcPosition())
}
