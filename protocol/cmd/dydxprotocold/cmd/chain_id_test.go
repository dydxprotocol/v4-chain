package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dydxprotocol/v4-chain/protocol/app/recoverylock"
)

// TestResolveChainID covers every branch of the chain ID resolution that
// decides whether the app requires the recovery lock's production manifest.
func TestResolveChainID(t *testing.T) {
	const mainnet, testnet = recoverylock.MainnetChainID, "dydx-testnet-4"
	genesis := func(chainID string) string { return `{"chain_id":"` + chainID + `","app_state":{}}` }
	defaultFile := filepath.Join("config", "genesis.json")
	otherFile := filepath.Join("data", "other-genesis.json")

	for name, tc := range map[string]struct {
		// files are written under the home directory before the call.
		files map[string]string
		flag  string
		// genesisFile is the genesis_file option; "ABS:" + path makes the
		// path absolute under a second directory.
		genesisFile  string
		want         string
		wantErr      string
		wantNotExist bool
	}{
		"no flag: the genesis chain ID is used": {
			files: map[string]string{defaultFile: genesis(testnet)},
			want:  testnet,
		},
		"no flag, mainnet genesis: mainnet": {
			files: map[string]string{defaultFile: genesis(mainnet)},
			want:  mainnet,
		},
		"flag equals a mainnet genesis": {
			files: map[string]string{defaultFile: genesis(mainnet)},
			flag:  mainnet,
			want:  mainnet,
		},
		"flag conflicts with a mainnet genesis: refused": {
			files:   map[string]string{defaultFile: genesis(mainnet)},
			flag:    testnet,
			wantErr: `recovery lock: chain ID "dydx-testnet-4" conflicts with genesis chain ID "dydx-mainnet-1"`,
		},
		"flag differs from a non-mainnet genesis: the flag is used": {
			files: map[string]string{defaultFile: genesis(testnet)},
			flag:  "localdydxprotocol",
			want:  "localdydxprotocol",
		},
		"mainnet flag with a non-mainnet genesis: the flag is used": {
			files: map[string]string{defaultFile: genesis(testnet)},
			flag:  mainnet,
			want:  mainnet,
		},
		"no genesis file and no flag: refused": {
			wantNotExist: true,
		},
		"no genesis file with a mainnet flag: the flag is used": {
			flag: mainnet,
			want: mainnet,
		},
		// Nothing checks the flag against the chain here. A mainnet node
		// started this way gets no recovery lock.
		"no genesis file with a non-mainnet flag: the flag is used unchecked": {
			flag: testnet,
			want: testnet,
		},
		"unreadable genesis with a flag: refused": {
			files:   map[string]string{defaultFile: "{"},
			flag:    testnet,
			wantErr: "failed to read genesis from file",
		},
		"unreadable genesis without a flag: refused": {
			files:   map[string]string{defaultFile: "{"},
			wantErr: "failed to read genesis from file",
		},
		"relative genesis_file: read under the home directory": {
			files: map[string]string{
				defaultFile: genesis(testnet),
				otherFile:   genesis(mainnet),
			},
			genesisFile: otherFile,
			flag:        testnet,
			wantErr:     "conflicts with genesis chain ID",
		},
		"absolute genesis_file: read as given": {
			files:       map[string]string{defaultFile: genesis(testnet)},
			genesisFile: "ABS:genesis.json",
			want:        mainnet,
		},
		"genesis_file missing with a flag: the default file is not used": {
			files:       map[string]string{defaultFile: genesis(mainnet)},
			genesisFile: otherFile,
			flag:        testnet,
			want:        testnet,
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			for path, contents := range tc.files {
				full := filepath.Join(home, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
				require.NoError(t, os.WriteFile(full, []byte(contents), 0o600))
			}
			genesisFile := tc.genesisFile
			if rest, ok := strings.CutPrefix(genesisFile, "ABS:"); ok {
				genesisFile = filepath.Join(t.TempDir(), rest)
				require.True(t, filepath.IsAbs(genesisFile))
				require.NoError(t, os.WriteFile(genesisFile, []byte(genesis(mainnet)), 0o600))
			}

			got, err := resolveChainID(home, tc.flag, genesisFile)
			switch {
			case tc.wantNotExist:
				require.ErrorIs(t, err, os.ErrNotExist)
				require.Empty(t, got)
			case tc.wantErr != "":
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, got)
			default:
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}
