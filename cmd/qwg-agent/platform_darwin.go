//go:build darwin

package main

import "golang.org/x/sys/unix"

func readMacOSProductVersion() (string, error) {
	return unix.Sysctl("kern.osproductversion")
}
