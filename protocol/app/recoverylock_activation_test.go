//go:build recoverylock_test

package app_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"cosmossdk.io/store/rootmulti"
	snapshottypes "cosmossdk.io/store/snapshots/types"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/types"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app"
	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
	testapp "github.com/dydxprotocol/v4-chain/protocol/testutil/app"
	blocktimetypes "github.com/dydxprotocol/v4-chain/protocol/x/blocktime/types"
)

func queryActivation(t *testing.T, app *app.App, height int64, prove bool) *abci.ResponseQuery {
	t.Helper()
	res, err := app.Query(context.Background(), &abci.RequestQuery{
		Path: "/store/blocktime/key", Data: []byte("RecoveryLockActivation"), Height: height, Prove: prove,
	})
	require.NoError(t, err)
	require.Zero(t, res.Code, res.Log)
	return res
}

func TestRecoveryLockActivationCommitment(t *testing.T) {
	const activation = 3
	baseline := testapp.NewTestAppBuilder(t).WithGenesisDocFn(clobGenesis).
		WithNonDeterminismChecksEnabled(false).Build()
	require.Nil(t, baseline.App.RecoveryLock)

	list, params := lockConfig(t, activation, farExpiry)
	reset := recoverylock.UseTestConfig(list, params)
	defer reset()
	locked := testapp.NewTestAppBuilder(t).WithGenesisDocFn(clobGenesis).Build()

	baseline.AdvanceToBlock(activation-1, testapp.AdvanceToBlockOptions{})
	locked.AdvanceToBlock(activation-1, testapp.AdvanceToBlockOptions{})
	require.Equal(t, baseline.App.LastCommitID(), locked.App.LastCommitID())
	require.Empty(t, queryActivation(t, locked.App, activation-1, false).Value)

	// The harness restarts its disk-backed replica before finalizing the same block.
	baseline.AdvanceToBlock(activation, testapp.AdvanceToBlockOptions{})
	ctx := locked.AdvanceToBlock(activation, testapp.AdvanceToBlockOptions{})
	require.NotEqual(t, baseline.App.LastCommitID().Hash, locked.App.LastCommitID().Hash)
	require.Empty(t, queryActivation(t, baseline.App, activation, false).Value)

	paramsHash, listHash := sha256.Sum256(params), sha256.Sum256(list)
	expected := sha256.Sum256(append(paramsHash[:], listHash[:]...))
	res := queryActivation(t, locked.App, activation, true)
	require.Equal(t, expected[:], res.Value)
	require.NoError(t, rootmulti.DefaultProofRuntime().VerifyValue(
		res.ProofOps, locked.App.LastCommitID().Hash, "/blocktime/RecoveryLockActivation", expected[:],
	))
	restarted := locked.RestartCrashingApp()
	require.Equal(t, locked.App.LastCommitID(), restarted.LastCommitID())
	require.Equal(t, expected[:], queryActivation(t, restarted, activation, true).Value)

	exported, err := locked.App.ModuleManager.ExportGenesisForModules(
		ctx, locked.App.AppCodec(), []string{blocktimetypes.ModuleName},
	)
	require.NoError(t, err)
	imported := testapp.NewTestAppBuilder(t).WithGenesisDocFn(func() types.GenesisDoc {
		genesis := clobGenesis()
		var appState map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(genesis.AppState, &appState))
		appState[blocktimetypes.ModuleName] = exported[blocktimetypes.ModuleName]
		genesis.AppState, err = json.Marshal(appState)
		require.NoError(t, err)
		return genesis
	}).Build()
	imported.AdvanceToBlock(activation-1, testapp.AdvanceToBlockOptions{})
	require.Equal(t, expected[:], queryActivation(t, imported.App, activation-1, false).Value)

	restored := testapp.NewTestAppBuilder(t).WithGenesisDocFn(clobGenesis).Build()
	var snapshot bytes.Buffer
	require.NoError(t, locked.App.CommitMultiStore().Snapshot(activation, protoio.NewDelimitedWriter(&snapshot)))
	_, err = restored.App.CommitMultiStore().Restore(
		activation, snapshottypes.CurrentFormat, protoio.NewDelimitedReader(&snapshot, 32<<20),
	)
	require.NoError(t, err)
	require.Equal(t, locked.App.LastCommitID(), restored.App.LastCommitID())
	require.Equal(t, expected[:], queryActivation(t, restored.App, activation, true).Value)

	// A second recording attempt cannot replace the persisted digest.
	locked.App.BlockTimeKeeper.RecordRecoveryLockActivation(ctx, make([]byte, sha256.Size))
	require.Equal(t, expected[:], locked.App.BlockTimeKeeper.GetRecoveryLockActivation(ctx))
	locked.AdvanceToBlock(activation+1, testapp.AdvanceToBlockOptions{})
	require.Equal(t, expected[:], queryActivation(t, locked.App, activation+1, true).Value)
}
