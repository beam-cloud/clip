//go:build !linux

package clip

func setReadAhead(string, int) error { return nil }
