// SPDX-License-Identifier: MPL-2.0

package xrayrt

import (
	"sync/atomic"

	xlog "github.com/xtls/xray-core/common/log"
)

// Xray-core logs through one handler for the whole process. The one it
// installs by default writes every message, down to debug level, to standard
// output, and those messages name the destination of each connection. This
// package replaces it as soon as it is loaded, before any instance exists, so
// nothing the core logs reaches the embedding application's output.

var debugLog atomic.Pointer[func(line string)]

type logHandler struct{}

func (logHandler) Handle(message xlog.Message) {
	if sink := debugLog.Load(); sink != nil {
		(*sink)(message.String())
	}
}

func init() {
	xlog.RegisterHandler(logHandler{})
}

// SetDebugLog sends Xray-core's own log lines to sink, or discards them when
// sink is nil, which is the default. It is for debugging only: the lines name
// the destination of every connection, so a host must not store or upload
// them. sink is called from Xray's goroutines and must not block.
func SetDebugLog(sink func(line string)) {
	if sink == nil {
		debugLog.Store(nil)
		return
	}
	debugLog.Store(&sink)
}
