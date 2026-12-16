//go:build !(darwin || linux || freebsd || netbsd || openbsd || dragonfly)

package main

import "os"

// terminalWidth is unknown on this platform; 0 disables clipping.
func terminalWidth(f *os.File) int { return 0 }
