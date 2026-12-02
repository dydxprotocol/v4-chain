//go:build recoverylock_test

package recoverylock

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/stretchr/testify/require"
)

func TestUseTestConfig(t *testing.T) {
	ac := address.NewBech32Codec("dydx")
	listed, paramsJSON := readTestData(t)
	// The embedded manifest is the draft here, whatever params.json holds.
	useManifest(t, draftManifest(t))
	restore := UseTestConfig(listed, paramsJSON)
	// A failed assertion below must not leave the override for later tests.
	t.Cleanup(restore)
	cfg := MustConfig("localnet", ac, nil, nil)
	require.NotNil(t, cfg)
	require.Len(t, cfg.listed, 3)
	_, _, err := parseConfig(listedFile, paramsFile, ac, nil, false)
	require.ErrorIs(t, err, ErrNotSet)
	require.PanicsWithValue(t, fmt.Sprintf("recovery lock config for chain %q: %v", MainnetChainID, err), func() {
		MustConfig(MainnetChainID, ac, nil, nil)
	})
	restore()
	require.Nil(t, MustConfig("localnet", ac, nil, nil))
	bad := bytes.Replace(paramsJSON, []byte(`"list_count": 3`), []byte(`"list_count": 4`), 1)
	require.NotEqual(t, paramsJSON, bad)
	t.Cleanup(UseTestConfig(listed, bad))
	require.Panics(t, func() { MustConfig("localnet", ac, nil, nil) })
}
