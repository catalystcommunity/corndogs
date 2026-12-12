package logging

import (
	"runtime/debug"

	"github.com/rs/zerolog/log"
)

// LogPanic records the stack before the runtime terminates the process.
// Defer it at a goroutine entry point.
func LogPanic() {
	if v := recover(); v != nil {
		log.Error().Interface("panic", v).Bytes("stack", debug.Stack()).Msg("unhandled panic")
		panic(v)
	}
}
