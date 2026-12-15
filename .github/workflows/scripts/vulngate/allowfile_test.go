package main

import "testing"

// shippedAllowFile is the gateway's vulnerability policy, relative to this
// module.
const shippedAllowFile = "../../../../transports/vulnallow.txt"

// TestShippedAllowFileParses verifies the policy the release gate reads stays
// well formed: a broken entry would fail every release at the gate.
func TestShippedAllowFileParses(t *testing.T) {
	if _, err := loadAllowFile(shippedAllowFile); err != nil {
		t.Fatalf("%s: %v", shippedAllowFile, err)
	}
}
