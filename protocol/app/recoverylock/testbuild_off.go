//go:build !recoverylock_test

package recoverylock

// testBuild is false without the recoverylock_test tag. The production
// policy rejects test values and known test addresses.
const testBuild = false

// testConfigOverride never overrides the embedded configuration in a build
// without the recoverylock_test tag.
func testConfigOverride() (listed, paramsJSON []byte, ok bool) {
	return nil, nil, false
}
