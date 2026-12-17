// Package recoverylock enforces a height and time bounded policy for listed
// wallets. The configuration is embedded (params.json and listed.txt) and
// validated at startup.
//
// The production daemon requires a configured recovery lock. Local test
// binaries can use test values or omit the lock while params.json holds
// SET_BEFORE_TAG placeholders.
package recoverylock

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"cosmossdk.io/core/address"
	"cosmossdk.io/log"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
)

//go:embed listed.txt
var listedFile []byte

//go:embed params.json
var paramsFile []byte

// MinReleaseFeePayers is the minimum fee payer set size in release builds, so
// one lost or drained fee payer key does not stop the recovery.
const MinReleaseFeePayers = 2

// Placeholder marks a params.json field that must be set before a release is
// tagged. Only the fields in placeholderFields may hold it.
const Placeholder = "SET_BEFORE_TAG"

// placeholderFields are the params.json fields that may hold Placeholder, in
// sorted order.
var placeholderFields = []string{
	"activation_height",
	"activation_time_estimate",
	"estimate_ref_height",
	"estimate_ref_time",
	"expiry_time",
	"fee_payers",
}

// ErrNotSet reports a params.json that still holds placeholders.
var ErrNotSet = errors.New("recovery lock params.json still has " + Placeholder + " fields")

// ExpiryMarginSeconds is the margin required in release builds on top of two
// unbonding periods after the estimated activation time:
// expiry_time >= activation_time_estimate + 2 x unbonding_seconds + 7 days.
// Two periods because the attacker can fill all 7 unbonding entries of a
// delegation before the halt; an undelegation by the recovery operator can
// then only start when the first of those entries completes, up to one
// unbonding period after activation, and completes one period later.
const ExpiryMarginSeconds = 7 * 24 * 3600

// MaxReleaseWindowSeconds bounds expiry_time in release builds:
// expiry_time <= activation_time_estimate + 365 days, so a mistyped expiry
// cannot keep the listed wallets locked until another binary is released.
const MaxReleaseWindowSeconds = 365 * 24 * 3600

// The release estimate band is a sanity check around the block time of
// dydx-mainnet-1 (about 0.64 s per block over the 10000 blocks before height
// 116021119). MinReleaseUnbondingSeconds is the live staking unbonding_time
// of dydx-mainnet-1 (1814400 s). Use measured mainnet headers for releases.
const (
	MinMillisPerBlock          = 200
	MaxMillisPerBlock          = 5000
	MinReleaseUnbondingSeconds = 21 * 24 * 3600
)

type Config struct {
	activationDigest [sha256.Size]byte
	listed           map[string]struct{}
	recovery         []byte
	feePayers        map[string]struct{}
	activationHeight int64
	expiryTime       int64
}

func (c *Config) isListed(addr []byte) bool {
	_, ok := c.listed[string(addr)]
	return ok
}

// isRecovery reports whether destination is the recovery address of the
// listed wallet.
func (c *Config) isRecovery(wallet, destination []byte) bool {
	return c.isListed(wallet) && bytes.Equal(c.recovery, destination)
}

func (c *Config) isFeePayer(addr []byte) bool {
	_, ok := c.feePayers[string(addr)]
	return ok
}

// The seeded local-chain keys are public and must never enter a release.
func knownTestAddresses() map[string]bool {
	seeds := []string{"recoverylock-test-recovery", "recoverylock-unlisted"}
	for i := 0; i < 3; i++ {
		seeds = append(seeds, fmt.Sprintf("recoverylock-test-listed-%d", i))
	}
	for i := 0; i < 16; i++ {
		seeds = append(seeds, fmt.Sprintf("recoverylock-test-fee-payer-%d", i))
	}
	out := make(map[string]bool, len(seeds))
	for _, seed := range seeds {
		h := sha256.Sum256([]byte(seed))
		out[string((&secp256k1.PrivKey{Key: h[:]}).PubKey().Address())] = true
	}
	return out
}

type params struct {
	// RecoveryAddress receives every listed wallet's funds.
	RecoveryAddress  string   `json:"recovery_address"`
	FeePayers        []string `json:"fee_payers"`
	ActivationHeight int64    `json:"activation_height"`
	ExpiryTime       int64    `json:"expiry_time"`
	// ActivationTimeEstimate is the expected block time (unix seconds) of the
	// activation height; UnbondingSeconds is the chain's live staking
	// unbonding_time. Release builds require
	// expiry_time >= activation_time_estimate + 2 x unbonding_seconds + 7 days
	// (see ExpiryMarginSeconds).
	//
	// EstimateRefHeight and EstimateRefTime are a real mainnet block height
	// and its block time (unix seconds) taken when the config is built.
	// Release builds require activation_height > estimate_ref_height and the
	// implied block time (activation_time_estimate - estimate_ref_time) /
	// (activation_height - estimate_ref_height) within [MinMillisPerBlock,
	// MaxMillisPerBlock], which cross-checks the activation height against
	// the time estimate.
	//
	// Estimate method (at release time): take the latest block (height h0,
	// time t0; these are estimate_ref_height and estimate_ref_time) and the
	// block 10000 heights earlier (time t1) from a node; average block time
	// b = (t0 - t1) / 10000; estimate = t0 + (H - h0) * b rounded up to the
	// hour, where H is the activation height. Use the later of this and the
	// planned halt time. The 7 day margin absorbs block time drift and a slow
	// restart at the halt.
	ActivationTimeEstimate int64  `json:"activation_time_estimate"`
	UnbondingSeconds       int64  `json:"unbonding_seconds"`
	EstimateRefHeight      int64  `json:"estimate_ref_height"`
	EstimateRefTime        int64  `json:"estimate_ref_time"`
	ListSHA256             string `json:"list_sha256"`
	ListCount              int    `json:"list_count"`
	TestValues             bool   `json:"test_values"`
}

// paramKeys are the json tags of params (a test checks they match).
var paramKeys = map[string]bool{
	"recovery_address":         true,
	"fee_payers":               true,
	"activation_height":        true,
	"expiry_time":              true,
	"activation_time_estimate": true,
	"unbonding_seconds":        true,
	"estimate_ref_height":      true,
	"estimate_ref_time":        true,
	"list_sha256":              true,
	"list_count":               true,
	"test_values":              true,
}

// decodeParams checks case-sensitive field names, duplicate keys, value
// types, placeholders and trailing data before decoding an embedded
// manifest.
func decodeParams(b []byte, p *params) error {
	v, err := strictJSON(b)
	if err != nil {
		return err
	}
	top, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("params must be a JSON object")
	}
	for _, k := range slices.Sorted(maps.Keys(top)) {
		if !paramKeys[k] {
			return fmt.Errorf("unknown key %q", k)
		}
	}
	if unset := unsetFields(top); len(unset) > 0 {
		return fmt.Errorf("%w: %s", ErrNotSet, strings.Join(unset, ", "))
	}
	return json.Unmarshal(b, p)
}

// unsetFields returns the placeholderFields that hold Placeholder (as the
// value, or as an element of the fee_payers array), in sorted order. A
// placeholder in any other field is left to the type check, which refuses
// it.
func unsetFields(top map[string]any) []string {
	var unset []string
	for _, k := range placeholderFields {
		switch v := top[k].(type) {
		case string:
			if v == Placeholder {
				unset = append(unset, k)
			}
		case []any:
			for _, e := range v {
				if e == Placeholder {
					unset = append(unset, k)
					break
				}
			}
		}
	}
	return unset
}

func parseParams(b []byte) (params, error) {
	var p params
	err := decodeParams(b, &p)
	return p, err
}

// MainnetChainID identifies the network that requires the production manifest.
const MainnetChainID = "dydx-mainnet-1"

func source(chainID string) (listed, paramsJSON []byte, test bool) {
	if chainID == MainnetChainID {
		return listedFile, paramsFile, false
	}
	if listed, paramsJSON, ok := testConfigOverride(); ok {
		return listed, paramsJSON, true
	}
	return listedFile, paramsFile, testBuild
}

// MustConfig validates the manifest for the chain and logs its identifiers.
// Mainnet requires a complete production manifest. Other chains can run with
// placeholders and use test configurations only with the recoverylock_test tag.
func MustConfig(chainID string, ac address.Codec, blocked map[string]bool, logger log.Logger) *Config {
	listed, paramsJSON, test := source(chainID)
	paramsSum := fmt.Sprintf("%x", sha256.Sum256(paramsJSON))
	cfg, p, err := parseConfig(listed, paramsJSON, ac, blocked, test)
	if chainID != MainnetChainID && errors.Is(err, ErrNotSet) {
		if logger != nil {
			logger.Error("recovery lock not configured", "error", err.Error(),
				"params_sha256", paramsSum)
		}
		return nil
	}
	if err != nil {
		panic(fmt.Sprintf("recovery lock config for chain %q: %v", chainID, err))
	}
	if chainID != MainnetChainID && !p.TestValues {
		return nil
	}
	mode := "production"
	if test && p.TestValues {
		mode = "test"
	}
	if logger != nil {
		expiry := cfg.expiryTime
		logger.Info("recovery lock config",
			"mode", mode,
			"activation_height", cfg.activationHeight,
			"expiry_time", expiry,
			"expiry_utc", time.Unix(expiry, 0).UTC().Format(time.RFC3339),
			"recovery_address", p.RecoveryAddress,
			"params_sha256", paramsSum,
			"fee_payers", len(cfg.feePayers),
			"list_count", p.ListCount,
			"list_sha256", strings.ToLower(p.ListSHA256),
		)
	}
	return cfg
}

// checkEstimate cross-checks the activation height against the activation
// time estimate (release builds).
func checkEstimate(p params) error {
	if p.EstimateRefHeight <= 0 || p.EstimateRefTime <= 0 {
		return fmt.Errorf("estimate_ref_height and estimate_ref_time are required")
	}
	if p.ActivationHeight <= p.EstimateRefHeight {
		return fmt.Errorf(
			"activation_height %d must be above estimate_ref_height %d",
			p.ActivationHeight,
			p.EstimateRefHeight,
		)
	}
	if p.ActivationTimeEstimate <= p.EstimateRefTime {
		return fmt.Errorf("activation_time_estimate must be later than estimate_ref_time")
	}
	dh := p.ActivationHeight - p.EstimateRefHeight
	dt := p.ActivationTimeEstimate - p.EstimateRefTime
	// bounds keep the products below 2^63
	const limit = int64(1) << 40
	if dt >= limit || dh >= limit {
		return fmt.Errorf(
			"activation_time_estimate %d is not plausible after estimate_ref_time %d",
			p.ActivationTimeEstimate,
			p.EstimateRefTime,
		)
	}
	if dt*1000 < MinMillisPerBlock*dh || dt*1000 > MaxMillisPerBlock*dh {
		return fmt.Errorf(
			"implied block time %d ms ((activation_time_estimate - estimate_ref_time) / "+
				"(activation_height - estimate_ref_height)) is outside %d to %d ms",
			dt*1000/dh,
			MinMillisPerBlock,
			MaxMillisPerBlock,
		)
	}
	return nil
}

// parseConfig returns ErrNotSet (wrapped) while params.json holds
// placeholders.
func parseConfig(
	listed, paramsJSON []byte,
	ac address.Codec,
	blocked map[string]bool,
	test bool,
) (*Config, params, error) {
	p, err := parseParams(paramsJSON)
	if err != nil {
		return nil, p, fmt.Errorf("params: %w", err)
	}
	cfg, err := build(listed, p, ac, blocked, test)
	if err == nil {
		paramsHash, listHash := sha256.Sum256(paramsJSON), sha256.Sum256(listed)
		cfg.activationDigest = sha256.Sum256(append(paramsHash[:], listHash[:]...))
	}
	return cfg, p, err
}

func build(listed []byte, p params, ac address.Codec, blocked map[string]bool, test bool) (*Config, error) {
	if p.ActivationHeight <= 0 || p.ExpiryTime <= 0 {
		return nil, fmt.Errorf("activation height and expiry time must be positive")
	}
	if len(p.FeePayers) == 0 || len(p.FeePayers) > 16 {
		return nil, fmt.Errorf("need 1 to 16 fee payers")
	}

	if !test {
		if p.TestValues {
			return nil, fmt.Errorf("test values require a non-mainnet chain and the recoverylock_test tag")
		}
		if len(p.FeePayers) < MinReleaseFeePayers {
			return nil, fmt.Errorf(
				"release builds need at least %d fee payers, got %d",
				MinReleaseFeePayers,
				len(p.FeePayers),
			)
		}
		if p.ActivationTimeEstimate <= 0 {
			return nil, fmt.Errorf("activation_time_estimate is required")
		}
		if p.UnbondingSeconds < MinReleaseUnbondingSeconds {
			return nil, fmt.Errorf(
				"unbonding_seconds %d is below the mainnet unbonding time %d",
				p.UnbondingSeconds,
				MinReleaseUnbondingSeconds,
			)
		}
		if p.UnbondingSeconds > 365*24*3600 {
			return nil, fmt.Errorf("unbonding_seconds %d is not plausible", p.UnbondingSeconds)
		}
		if err := checkEstimate(p); err != nil {
			return nil, err
		}
		if p.ExpiryTime-p.ActivationTimeEstimate < 2*p.UnbondingSeconds+ExpiryMarginSeconds {
			return nil, fmt.Errorf(
				"expiry_time must allow two unbonding periods and seven days after the activation estimate",
			)
		}
		if p.ExpiryTime-p.ActivationTimeEstimate > MaxReleaseWindowSeconds {
			return nil, fmt.Errorf("expiry_time must be at most one year after the activation estimate")
		}
	}
	if err := checkListHash("listed.txt", listed, p.ListSHA256); err != nil {
		return nil, err
	}
	decode := walletDecoder(ac, blocked, test)
	cfg := &Config{
		listed:           make(map[string]struct{}),
		feePayers:        make(map[string]struct{}, len(p.FeePayers)),
		activationHeight: p.ActivationHeight,
		expiryTime:       p.ExpiryTime,
	}
	lines := strings.Split(string(listed), "\n")
	count := 0
	listedKeys := make(map[string]struct{}, len(lines))
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		wallet, err := decode(fmt.Sprintf("list line %d", i+1), line)
		if err != nil {
			return nil, err
		}
		if _, duplicate := listedKeys[string(wallet)]; duplicate {
			return nil, fmt.Errorf("duplicate listed wallet on line %d", i+1)
		}
		listedKeys[string(wallet)] = struct{}{}
		count++
	}
	if count == 0 || count != p.ListCount {
		return nil, fmt.Errorf("listed.txt has %d wallets, expected a nonempty list of %d", count, p.ListCount)
	}
	recovery, err := decode("recovery address", p.RecoveryAddress)
	if err != nil {
		return nil, err
	}
	if _, isListed := listedKeys[string(recovery)]; isListed {
		return nil, fmt.Errorf("the recovery address cannot be a listed wallet")
	}
	cfg.listed = listedKeys
	cfg.recovery = recovery
	for i, value := range p.FeePayers {
		payer, err := decode(fmt.Sprintf("fee payer %d", i), value)
		if err != nil {
			return nil, err
		}
		key := string(payer)
		if cfg.isListed(payer) || bytes.Equal(payer, recovery) || cfg.isFeePayer(payer) {
			return nil, fmt.Errorf("fee payer %d overlaps a listed wallet, recovery address or another fee payer", i)
		}
		cfg.feePayers[key] = struct{}{}
	}
	return cfg, nil
}

func checkListHash(name string, data []byte, expected string) error {
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(got, expected) {
		return fmt.Errorf("%s sha256 %s does not match params %s", name, got, expected)
	}
	return nil
}

func walletDecoder(ac address.Codec, blocked map[string]bool, test bool) func(string, string) ([]byte, error) {
	known := knownTestAddresses()
	return func(what, s string) ([]byte, error) {
		b, err := ac.StringToBytes(s)
		if err != nil {
			return nil, fmt.Errorf("%s %q: %w", what, s, err)
		}
		if len(b) != 20 {
			return nil, fmt.Errorf("%s %q has %d bytes, want 20", what, s, len(b))
		}
		if !test && known[string(b)] {
			return nil, fmt.Errorf("%s %q is a known test address", what, s)
		}
		canon, err := ac.BytesToString(b)
		if err != nil {
			return nil, err
		}
		if _, isBlocked := blocked[canon]; isBlocked {
			return nil, fmt.Errorf("%s %q is a module account or blocked address", what, s)
		}
		return b, nil
	}
}
