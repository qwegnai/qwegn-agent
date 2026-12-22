//go:build !darwin

package main

import "errors"

func readMacOSProductVersion() (string, error) {
	return "", errors.New("not running on darwin")
}
