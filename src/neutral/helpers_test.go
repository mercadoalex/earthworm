package neutral

import "runtime"

func runtimeNumGoroutine() int { return runtime.NumGoroutine() }
