package git

// limitMemory does nothing: macOS has no call that limits another process,
// and os/exec cannot set a limit between fork and exec.
func limitMemory(int, uint64) error { return nil }
