//go:build !e2e

package ui

import (
	"sync/atomic"

	"github.com/egoist/mygo"
)

func startE2EBridge(*mygo.Application, *mygo.Window, *State, *atomic.Bool, *atomic.Bool) func() {
	return func() {}
}
