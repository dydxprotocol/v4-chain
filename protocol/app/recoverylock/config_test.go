package recoverylock

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/stretchr/testify/require"
)

func readTestData(t *testing.T) (listed, paramsJSON []byte) {
	t.Helper()
	listed, err := os.ReadFile("testdata/listed.txt")
	require.NoError(t, err)
	paramsJSON, err = os.ReadFile("testdata/params.json")
	require.NoError(t, err)
	return listed, paramsJSON
}

// committedPlaceholderFields are the params.json fields that hold Placeholder
// until the release values are set before the tag.
var committedPlaceholderFields = []string{
	"activation_height",
	"activation_time_estimate",
	"estimate_ref_height",
	"estimate_ref_time",
	"expiry_time",
}

// draftManifest returns the committed params.json with every release field
// holding Placeholder. The tests of the placeholder rules use it instead of
// the embedded file, so they hold before and after the release values are set.
func draftManifest(t *testing.T) []byte {
	t.Helper()
	return fill(t, committedPlaceholderFields...)
}

// useManifest embeds paramsJSON as params.json until the test ends.
func useManifest(t *testing.T, paramsJSON []byte) {
	t.Helper()
	committed := paramsFile
	t.Cleanup(func() { paramsFile = committed })
	paramsFile = paramsJSON
}

// TestEmbeddedManifest: the committed params.json is either the draft, with
// exactly the release fields pending, or a manifest that passes the release
// rules. A partly filled manifest fails.
func TestEmbeddedManifest(t *testing.T) {
	ac := address.NewBech32Codec("dydx")
	cfg, _, err := parseConfig(listedFile, paramsFile, ac, nil, false)
	if errors.Is(err, ErrNotSet) {
		require.EqualError(t, err, "params: "+ErrNotSet.Error()+": "+strings.Join(committedPlaceholderFields, ", "))
		require.Nil(t, cfg)
		return
	}
	require.NoError(t, err)
	require.Len(t, cfg.listed, 582)
}

// TestDraftConfigNotSet: while params.json holds placeholders, a non-mainnet
// app wires no lock.
func TestDraftConfigNotSet(t *testing.T) {
	ac := address.NewBech32Codec("dydx")
	draft := draftManifest(t)
	for _, test := range []bool{false, true} {
		cfg, _, err := parseConfig(listedFile, draft, ac, nil, test)
		require.ErrorIs(t, err, ErrNotSet)
		require.ErrorContains(t, err, strings.Join(committedPlaceholderFields, ", "))
		require.Nil(t, cfg)
	}
	useManifest(t, draft)
	require.Nil(t, MustConfig("localnet", ac, nil, nil))
	require.Nil(t, New(nil, nil, ac, nil, nil, nil))
}

func TestMainnetStartupManifest(t *testing.T) {
	ac := address.NewBech32Codec("dydx")
	production, draft := fill(t), draftManifest(t)
	backingParams, backingList := paramsFile, listedFile
	t.Cleanup(func() { paramsFile, listedFile = backingParams, backingList })

	paramsFile = draft
	_, _, err := parseConfig(listedFile, draft, ac, nil, false)
	require.ErrorIs(t, err, ErrNotSet)
	require.PanicsWithValue(t, fmt.Sprintf("recovery lock config for chain %q: %v", MainnetChainID, err), func() {
		MustConfig(MainnetChainID, ac, nil, nil)
	})

	require.Nil(t, MustConfig("localnet", ac, nil, nil))

	listedFile, paramsFile = readTestData(t)
	require.PanicsWithValue(t,
		`recovery lock config for chain "dydx-mainnet-1": test values require a non-mainnet chain `+
			"and the recoverylock_test tag",
		func() { MustConfig(MainnetChainID, ac, nil, nil) })

	listedFile, paramsFile = backingList, production
	require.NotNil(t, MustConfig(MainnetChainID, ac, nil, nil))
	require.Nil(t, MustConfig("localnet", ac, nil, nil))
}

// Release values for the committed manifest in TestCommittedManifest: a real
// dydx-mainnet-1 block (height 116021119, 2026-11-30T19:00:52Z) as the
// estimate reference and an activation height one million blocks later at
// the measured 0.64 s per block.
const (
	testRefHeight        = 116021119
	testRefTime          = 1796065252
	testActivationHeight = testRefHeight + 1_000_000
	testActivationTime   = testRefTime + 641_500
)

// fill sets the release fields of the committed params.json to release
// values, except the fields in keep, which hold Placeholder. The result does
// not depend on whether the committed file still holds placeholders.
func fill(t *testing.T, keep ...string) []byte {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(paramsFile, &m))
	values := map[string]any{
		"activation_height":        testActivationHeight,
		"activation_time_estimate": testActivationTime,
		"estimate_ref_height":      testRefHeight,
		"estimate_ref_time":        testRefTime,
		"expiry_time":              testActivationTime + 2*MinReleaseUnbondingSeconds + ExpiryMarginSeconds,
	}
	for _, k := range committedPlaceholderFields {
		if slices.Contains(keep, k) {
			m[k] = Placeholder
		} else {
			m[k] = values[k]
		}
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	return b
}

// TestCommittedManifest checks the committed list and recovery address and
// that the committed params.json passes the release rules once the
// placeholders are set, and not before.
func TestCommittedManifest(t *testing.T) {
	ac := address.NewBech32Codec("dydx")
	lines := strings.Split(strings.TrimSuffix(string(listedFile), "\n"), "\n")
	require.Len(t, lines, 582)
	require.True(t, slices.IsSorted(lines), "listed.txt is sorted")
	require.Len(t, slices.Compact(slices.Clone(lines)), len(lines), "listed.txt has no duplicates")
	var p params
	require.NoError(t, json.Unmarshal(fill(t), &p))
	require.Equal(t, "dydx1atuap9kfnt6y8ykvn3437e7j3z8qffh3fjalwt", p.RecoveryAddress)
	require.NotContains(t, lines, p.RecoveryAddress)
	require.Equal(t, int64(MinReleaseUnbondingSeconds), p.UnbondingSeconds)
	require.False(t, p.TestValues)
	require.Equal(t, len(lines), p.ListCount)

	cfg, _, err := parseConfig(listedFile, fill(t), ac, nil, false)
	require.NoError(t, err)
	require.Len(t, cfg.listed, 582)
	for _, line := range lines {
		b, err := ac.StringToBytes(line)
		require.NoError(t, err)
		require.True(t, cfg.isListed(b), line)
	}
	for _, k := range committedPlaceholderFields {
		_, _, err := parseConfig(listedFile, fill(t, k), ac, nil, false)
		require.ErrorIs(t, err, ErrNotSet, k)
		require.ErrorContains(t, err, k)
	}
	// A placeholder in any other field is a type error, not a pending field.
	filled := string(fill(t))
	bad := strings.Replace(filled, `"list_count":582`, `"list_count":"`+Placeholder+`"`, 1)
	require.NotEqual(t, filled, bad)
	_, _, err = parseConfig(listedFile, []byte(bad), ac, nil, false)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotSet)
	// The list is bound to the manifest.
	_, _, err = parseConfig(listedFile[:len(listedFile)-1], fill(t), ac, nil, false)
	require.ErrorContains(t, err, "sha256")
}

func TestTestDataConfig(t *testing.T) {
	ac := address.NewBech32Codec("dydx")
	listed, paramsJSON := readTestData(t)
	cfg, p, err := parseConfig(listed, paramsJSON, ac, nil, true)
	require.NoError(t, err)
	require.True(t, p.TestValues)
	require.Len(t, cfg.listed, 3)
	require.Len(t, cfg.feePayers, 8)
	for i := 0; i < 3; i++ {
		digest := sha256.Sum256([]byte(fmt.Sprintf("recoverylock-test-listed-%d", i)))
		key := &secp256k1.PrivKey{Key: digest[:]}
		require.True(t, cfg.isListed(key.PubKey().Address()))
	}
	for i := 0; i < 8; i++ {
		digest := sha256.Sum256([]byte(fmt.Sprintf("recoverylock-test-fee-payer-%d", i)))
		key := &secp256k1.PrivKey{Key: digest[:]}
		require.True(t, cfg.isFeePayer(key.PubKey().Address()))
	}
	for _, wallet := range slices.Sorted(maps.Keys(cfg.listed)) {
		require.True(t, knownTestAddresses()[wallet])
	}
	require.True(t, knownTestAddresses()[string(cfg.recovery)])
	// release rules refuse the test values
	_, _, err = parseConfig(listed, paramsJSON, ac, nil, false)
	require.ErrorContains(t, err, "test values")
}

func TestConfigValidation(t *testing.T) {
	ac := address.NewBech32Codec("dydx")
	encode := func(i byte) string {
		s, err := ac.BytesToString(bytes.Repeat([]byte{i}, 20))
		require.NoError(t, err)
		return s
	}
	listed := []byte(encode(1) + "\n" + encode(2) + "\n")
	valid := func() params {
		return params{
			RecoveryAddress:        encode(3),
			FeePayers:              []string{encode(5), encode(6)},
			ActivationHeight:       20_000_000,
			EstimateRefHeight:      19_990_000,
			EstimateRefTime:        1_700_000_000,
			ActivationTimeEstimate: 1_700_006_300,
			UnbondingSeconds:       MinReleaseUnbondingSeconds,
			ExpiryTime:             1_700_006_300 + 2*MinReleaseUnbondingSeconds + ExpiryMarginSeconds,
			ListCount:              2, ListSHA256: fmt.Sprintf("%x", sha256.Sum256(listed)),
		}
	}
	cfg, err := build(listed, valid(), ac, nil, false)
	require.NoError(t, err)
	require.True(t, cfg.isRecovery(bytes.Repeat([]byte{1}, 20), bytes.Repeat([]byte{3}, 20)))
	require.True(t, cfg.isRecovery(bytes.Repeat([]byte{2}, 20), bytes.Repeat([]byte{3}, 20)))
	require.False(t, cfg.isRecovery(bytes.Repeat([]byte{1}, 20), bytes.Repeat([]byte{4}, 20)))
	require.False(t, cfg.isRecovery(bytes.Repeat([]byte{4}, 20), bytes.Repeat([]byte{3}, 20)), "only for listed wallets")
	latest := valid()
	latest.ExpiryTime = latest.ActivationTimeEstimate + MaxReleaseWindowSeconds
	_, err = build(listed, latest, ac, nil, false)
	require.NoError(t, err)
	_, err = build(listed, valid(), ac, map[string]bool{encode(3): false}, false)
	require.ErrorContains(t, err, "module account")
	for _, tt := range []struct {
		name string
		edit func(*params)
		want string
	}{
		{"wrong hash", func(p *params) { p.ListSHA256 = "bad" }, "sha256"},
		{"wrong count", func(p *params) { p.ListCount++ }, "expected a nonempty list"},
		{"missing recovery", func(p *params) { p.RecoveryAddress = "" }, "recovery address"},
		{"recovery is listed", func(p *params) { p.RecoveryAddress = encode(2) }, "cannot be a listed wallet"},
		{"payer is recovery", func(p *params) { p.FeePayers[0] = encode(3) }, "overlaps"},
		{"payer is listed", func(p *params) { p.FeePayers[0] = encode(1) }, "overlaps"},
		{"duplicate payer", func(p *params) { p.FeePayers[0] = p.FeePayers[1] }, "overlaps"},
		{"one release payer", func(p *params) { p.FeePayers = p.FeePayers[:1] }, "at least 2 fee payers"},
		{"test address", func(p *params) {
			_, paramsJSON := readTestData(t)
			fixtures, err := parseParams(paramsJSON)
			require.NoError(t, err)
			p.FeePayers[0] = fixtures.FeePayers[0]
		}, "known test address"},
		{"test values", func(p *params) { p.TestValues = true }, "test values"},
		{"bad estimate", func(p *params) { p.ActivationHeight += 10_000_000 }, "implied block time"},
		{"short unbonding time", func(p *params) { p.UnbondingSeconds-- }, "below the mainnet unbonding time"},
		{"early expiry", func(p *params) { p.ExpiryTime-- }, "two unbonding periods"},
		{"late expiry", func(p *params) {
			p.ExpiryTime = p.ActivationTimeEstimate + MaxReleaseWindowSeconds + 1
		}, "at most one year"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := valid()
			tt.edit(&p)
			_, err := build(listed, p, ac, nil, false)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestStrictParams(t *testing.T) {
	for _, json := range []string{
		`{"List_count":3}`, `{"unknown":3}`, `{"list_count":3,"list_count":3}`,
		`{"recovery_address":"a","recovery_address":"b"}`, `{"enabled":true}`,
		`{"fee_payers":[7]}`, `{"list_count":3} {}`,
	} {
		_, err := parseParams([]byte(json))
		require.Error(t, err, "%s", json)
	}
	// Unknown keys are reported in sorted order, whatever the map order.
	for i := 0; i < 20; i++ {
		_, err := parseParams([]byte(`{"zeta":1,"beta":2,"alpha":3}`))
		require.EqualError(t, err, `unknown key "alpha"`)
	}
}

// TestParamKeysMatchStructTags: paramKeys lists exactly the json tags of
// params.
func TestParamKeysMatchStructTags(t *testing.T) {
	tags := map[string]bool{}
	typ := reflect.TypeOf(params{})
	for i := 0; i < typ.NumField(); i++ {
		tags[strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]] = true
	}
	require.Equal(t, tags, paramKeys)
	for _, k := range placeholderFields {
		require.True(t, paramKeys[k], k)
	}
	require.True(t, slices.IsSorted(placeholderFields))
}
