//go:build !linux

package usqltls

func protectSession() error { return nil }
