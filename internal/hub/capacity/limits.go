// Package capacity defines the shared node admission policy, not a load guarantee.
package capacity

import "errors"

const DefaultMaxNodes = 32
const MaxRecords = 128

// Resolve preserves old configurations: absent/zero means the default.
func Resolve(value int) (int, error) {
	if value == 0 {
		return DefaultMaxNodes, nil
	}
	if value < 1 || value > MaxRecords {
		return 0, errors.New("max_nodes must be 1-128, or 0 for the default 32")
	}
	return value, nil
}
