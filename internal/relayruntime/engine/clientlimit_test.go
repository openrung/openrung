// SPDX-License-Identifier: GPL-3.0-or-later

package engine

import (
	"testing"

	"openrung/internal/connlimit"
)

func TestMaxClientConnsDefault(t *testing.T) {
	for _, c := range []struct{ configured, want int }{
		{0, connlimit.DefaultMaxPerClient},
		{40, 40},
		{-1, -1}, // disabled
	} {
		if got := (Config{MaxClientConns: c.configured}).withDefaults().MaxClientConns; got != c.want {
			t.Errorf("MaxClientConns=%d: got %d, want %d", c.configured, got, c.want)
		}
	}
}
