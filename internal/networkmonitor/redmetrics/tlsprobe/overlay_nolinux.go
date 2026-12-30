//go:build !linux

package tlsprobe

func isOverlay(string) bool { return false }
