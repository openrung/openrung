// SPDX-License-Identifier: MPL-2.0

package main

import "testing"

// An observation identifies the network by something that stays the same
// while the machine stays put: two in a row must be equal, or every SIGHUP
// would read as a move to another network.
func TestObserveNetworkIsStable(t *testing.T) {
	first, second := observeNetwork(), observeNetwork()
	if first != second {
		t.Fatalf("two observations of one network differ: %+v, then %+v", first, second)
	}
	if first.Up != (first.Fingerprint != "") {
		t.Fatalf("an observation is up exactly when it names a source address: %+v", first)
	}
}
