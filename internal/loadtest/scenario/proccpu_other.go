//go:build loadtest && !windows

package scenario

// procCPU is not read outside Windows: the samples fall back on the Go
// runtime's estimate the bot publishes.
func procCPU(int) float64 { return 0 }
