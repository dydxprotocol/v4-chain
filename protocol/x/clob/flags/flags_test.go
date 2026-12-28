package flags_test

import (
	"fmt"
	"testing"

	"github.com/dydxprotocol/v4-chain/protocol/mocks"
	"github.com/dydxprotocol/v4-chain/protocol/x/clob/flags"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestAddFlagsToCommand(t *testing.T) {
	cmd := cobra.Command{}

	flags.AddClobFlagsToCmd(&cmd)
	tests := map[string]struct {
		flagName string
	}{
		fmt.Sprintf("Has %s flag", flags.MaxLiquidationAttemptsPerBlock): {
			flagName: flags.MaxLiquidationAttemptsPerBlock,
		},
		fmt.Sprintf("Has %s flag", flags.MaxDeleveragingAttemptsPerBlock): {
			flagName: flags.MaxDeleveragingAttemptsPerBlock,
		},
		fmt.Sprintf("Has %s flag", flags.MevTelemetryHosts): {
			flagName: flags.MevTelemetryHosts,
		},
		fmt.Sprintf("Has %s flag", flags.MevTelemetryIdentifier): {
			flagName: flags.MevTelemetryIdentifier,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, cmd.Flags().FlagUsages(), tc.flagName)
		})
	}
}

func TestGetFlagValuesFromOptions(t *testing.T) {
	tests := map[string]struct {
		// Parameters.
		optsMap map[string]any

		// Expectations.
		expectedMaxLiquidationAttemptsPerBlock      uint32
		expectedMaxDeleveragingAttemptsPerBlock     uint32
		expectedMaxDeleveragingSubaccountsToIterate uint32
		expectedMevTelemetryHosts                   []string
		expectedMevTelemetryIdentifier              string
	}{
		"Sets to default if unset": {
			expectedMaxLiquidationAttemptsPerBlock:      flags.DefaultMaxLiquidationAttemptsPerBlock,
			expectedMaxDeleveragingAttemptsPerBlock:     flags.DefaultMaxDeleveragingAttemptsPerBlock,
			expectedMaxDeleveragingSubaccountsToIterate: flags.DefaultMaxDeleveragingSubaccountsToIterate,
			expectedMevTelemetryHosts:                   flags.DefaultMevTelemetryHosts,
			expectedMevTelemetryIdentifier:              flags.DefaultMevTelemetryIdentifier,
		},
		"Sets values from options with one host": {
			optsMap: map[string]any{
				flags.MaxLiquidationAttemptsPerBlock:      uint32(50),
				flags.MaxDeleveragingAttemptsPerBlock:     uint32(25),
				flags.MaxDeleveragingSubaccountsToIterate: uint32(100),
				flags.MevTelemetryHosts:                   "https://localhost:13137",
				flags.MevTelemetryIdentifier:              "node-agent-01",
			},
			expectedMaxLiquidationAttemptsPerBlock:      uint32(50),
			expectedMaxDeleveragingAttemptsPerBlock:     uint32(25),
			expectedMaxDeleveragingSubaccountsToIterate: uint32(100),
			expectedMevTelemetryHosts:                   []string{"https://localhost:13137"},
			expectedMevTelemetryIdentifier:              "node-agent-01",
		},
		"Sets values from options with multiple hosts": {
			optsMap: map[string]any{
				flags.MaxLiquidationAttemptsPerBlock:      uint32(50),
				flags.MaxDeleveragingAttemptsPerBlock:     uint32(25),
				flags.MaxDeleveragingSubaccountsToIterate: uint32(100),
				flags.MevTelemetryHosts:                   "https://localhost:13137,https://example.dev:443",
				flags.MevTelemetryIdentifier:              "node-agent-01",
			},
			expectedMaxLiquidationAttemptsPerBlock:      uint32(50),
			expectedMaxDeleveragingAttemptsPerBlock:     uint32(25),
			expectedMaxDeleveragingSubaccountsToIterate: uint32(100),
			expectedMevTelemetryHosts:                   []string{"https://localhost:13137", "https://example.dev:443"},
			expectedMevTelemetryIdentifier:              "node-agent-01",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mockOpts := mocks.AppOptions{}
			mockOpts.On("Get", mock.AnythingOfType("string")).
				Return(func(key string) interface{} {
					return tc.optsMap[key]
				})

			flags := flags.GetClobFlagValuesFromOptions(&mockOpts)
			require.Equal(
				t,
				tc.expectedMevTelemetryHosts,
				flags.MevTelemetryHosts,
			)
			require.Equal(
				t,
				tc.expectedMevTelemetryIdentifier,
				flags.MevTelemetryIdentifier,
			)
			require.Equal(
				t,
				tc.expectedMaxLiquidationAttemptsPerBlock,
				flags.MaxLiquidationAttemptsPerBlock,
			)
			require.Equal(
				t,
				tc.expectedMaxDeleveragingAttemptsPerBlock,
				flags.MaxDeleveragingAttemptsPerBlock,
			)
			require.Equal(
				t,
				tc.expectedMaxDeleveragingSubaccountsToIterate,
				flags.MaxDeleveragingSubaccountsToIterate,
			)
		})
	}
}

func TestGetFlagValuesFromOptions_ShortTermTokenBucket(t *testing.T) {
	cmd := cobra.Command{}
	flags.AddClobFlagsToCmd(&cmd)
	for _, name := range []string{
		flags.ShortTermTokenBucketEnabled,
		flags.ShortTermTokenBucketShadow,
		flags.ShortTermTokenBucketMinCapacity,
		flags.ShortTermTokenBucketBurstBlocks,
		flags.ShortTermTokenBucketVolumePerOrder,
		flags.ShortTermTokenBucketCollateralPerOrder,
	} {
		require.Contains(t, cmd.Flags().FlagUsages(), name)
	}

	optsMap := map[string]any{
		flags.ShortTermTokenBucketEnabled:            false,
		flags.ShortTermTokenBucketShadow:             true,
		flags.ShortTermTokenBucketMinCapacity:        uint32(7),
		flags.ShortTermTokenBucketBurstBlocks:        uint32(8),
		flags.ShortTermTokenBucketVolumePerOrder:     uint64(9),
		flags.ShortTermTokenBucketCollateralPerOrder: uint64(10),
	}
	mockOpts := mocks.AppOptions{}
	mockOpts.On("Get", mock.AnythingOfType("string")).
		Return(func(key string) interface{} {
			return optsMap[key]
		})

	got := flags.GetClobFlagValuesFromOptions(&mockOpts)
	require.False(t, got.ShortTermTokenBucketEnabled)
	require.True(t, got.ShortTermTokenBucketShadow)
	require.Equal(t, uint32(7), got.ShortTermTokenBucketMinCapacity)
	require.Equal(t, uint32(8), got.ShortTermTokenBucketBurstBlocks)
	require.Equal(t, uint64(9), got.ShortTermTokenBucketVolumePerOrder)
	require.Equal(t, uint64(10), got.ShortTermTokenBucketCollateralPerOrder)
	require.True(t, flags.GetDefaultClobFlags().ShortTermTokenBucketEnabled)
}

func TestGetFlagValuesFromOptions_OperationsQueueCapShadow(t *testing.T) {
	cmd := cobra.Command{}
	flags.AddClobFlagsToCmd(&cmd)
	require.Contains(t, cmd.Flags().FlagUsages(), flags.OperationsQueueCapShadow)
	require.True(t, flags.GetDefaultClobFlags().OperationsQueueCapShadow)

	mockOpts := mocks.AppOptions{}
	mockOpts.On("Get", mock.AnythingOfType("string")).
		Return(func(key string) interface{} {
			if key == flags.OperationsQueueCapShadow {
				return false
			}
			return nil
		})
	require.False(t, flags.GetClobFlagValuesFromOptions(&mockOpts).OperationsQueueCapShadow)
}
