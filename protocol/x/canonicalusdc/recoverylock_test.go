//go:build recoverylock_test

package canonicalusdc_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
	"github.com/dydxprotocol/v4-chain/protocol/dtypes"
	"github.com/dydxprotocol/v4-chain/protocol/testutil/constants"
	"github.com/dydxprotocol/v4-chain/protocol/x/canonicalusdc/types"
)

func TestRecoveryLockCanonicalUSDCInjectiveDebit(t *testing.T) {
	checkRecoveryLockCanonicalDebit(t, dispatchInjectiveChannel, types.Route_ROUTE_INJECTIVE)
}

func TestRecoveryLockCanonicalUSDCNobleDebit(t *testing.T) {
	checkRecoveryLockCanonicalDebit(t, dispatchNobleChannel, types.Route_ROUTE_NOBLE)
}

func checkRecoveryLockCanonicalDebit(t *testing.T, channel string, route types.Route) {
	t.Helper()
	list := []byte(dispatchOwner.String() + "\n")
	digest := sha256.Sum256(list)
	config, err := json.Marshal(map[string]any{
		"recovery_address":  constants.CarlAccAddress.String(),
		"fee_payers":        []string{constants.BobAccAddress.String()},
		"activation_height": 2,
		"expiry_time":       4102444800,
		"list_sha256":       hex.EncodeToString(digest[:]),
		"list_count":        1,
		"test_values":       true,
	})
	require.NoError(t, err)
	t.Cleanup(recoverylock.UseTestConfig(list, config))

	env := newDispatchEnv(t)
	require.NotNil(t, env.app.RecoveryLock)
	env.ctx, _ = env.ctx.CacheContext()
	bank := env.app.BankKeeper
	msg := env.withdrawal(channel)
	require.NoError(t, bank.SendCoins(env.ctx.WithBlockHeight(1), dispatchOwner, dispatchGrantee, sdk.NewCoins(msg.Token)))
	env.ctx = env.ctx.WithBlockHeight(2)
	keeper := env.app.CanonicalUsdcKeeper
	handler := env.app.MsgServiceRouter().Handler(msg)
	require.NotNil(t, handler)
	before := snapshot(env)
	pendingBefore := keeper.GetAllPending(env.ctx)
	sequenceBefore, found := env.app.IBCKeeper.ChannelKeeper.GetNextSequenceSend(env.ctx, msg.SourcePort, channel)
	require.True(t, found)

	_, err = handler(env.ctx, msg)
	require.ErrorIs(t, err, recoverylock.ErrLocked)
	require.Equal(t, before, snapshot(env))
	require.Equal(t, pendingBefore, keeper.GetAllPending(env.ctx))
	sequenceAfter, found := env.app.IBCKeeper.ChannelKeeper.GetNextSequenceSend(env.ctx, msg.SourcePort, channel)
	require.True(t, found)
	require.Equal(t, sequenceBefore, sequenceAfter)

	if route == types.Route_ROUTE_INJECTIVE {
		exhausted, _ := env.ctx.CacheContext()
		limiter := env.app.RatelimitKeeper
		capacity := limiter.GetDenomCapacity(exhausted, env.controls.LogicalDenom)
		require.NotEmpty(t, capacity.CapacityList)
		capacity.CapacityList = []dtypes.SerializableInt{dtypes.ZeroInt()}
		limiter.SetDenomCapacity(exhausted, capacity)
		_, err := handler(exhausted, msg)
		require.ErrorIs(t, err, recoverylock.ErrLocked)
		require.Equal(t, before.owner, bank.GetBalance(exhausted, dispatchOwner, env.controls.LogicalDenom).Amount.Int64())
		require.Equal(t, capacity, limiter.GetDenomCapacity(exhausted, env.controls.LogicalDenom))
		require.Equal(t, pendingBefore, keeper.GetAllPending(exhausted))
	}

	msg.Sender = dispatchGrantee.String()
	_, err = handler(env.ctx, msg)
	require.NoError(t, err)
	require.Zero(t, env.balance(dispatchGrantee, env.controls.LogicalDenom))
	control := snapshot(env)
	require.Equal(t, before.owner, control.owner)
	control.owner -= dispatchAmount
	requireInFlight(t, route, before, control)
	pending := keeper.GetAllPending(env.ctx)
	require.Len(t, pending, 1)
	require.Equal(t, route, pending[0].Route)
	require.Equal(t, dispatchGrantee.String(), pending[0].Sender)
	require.Equal(t, sequenceBefore, pending[0].Sequence)
	env.requireInvariant()
}
