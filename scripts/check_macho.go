//go:build ignore

package main

import (
	"debug/macho"
	"fmt"
	"os"
	"slices"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "usage: check_macho <path-to-darwin-arm64-binary>\n")
		os.Exit(2)
	}
	path := os.Args[1]
	f, err := macho.Open(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: open Mach-O %s: %v\n", path, err)
		os.Exit(1)
	}
	defer func() { _ = f.Close() }()

	if f.Cpu != macho.CpuArm64 {
		fmt.Fprintf(os.Stderr, "FAIL: %s CPU is %s, want CpuArm64\n", path, f.Cpu)
		os.Exit(1)
	}

	libs, err := f.ImportedLibraries()
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: read imported libraries from %s: %v\n", path, err)
		os.Exit(1)
	}

	allowed := []string{
		"/usr/lib/libSystem.B.dylib",
		"/usr/lib/libresolv.9.dylib",
		"/System/Library/Frameworks/CoreFoundation.framework/Versions/A/CoreFoundation",
		"/System/Library/Frameworks/Security.framework/Versions/A/Security",
	}

	var disallowed []string
	for _, lib := range libs {
		if !slices.Contains(allowed, lib) {
			disallowed = append(disallowed, lib)
		}
	}
	if len(disallowed) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: non-system dynamic libraries linked in %s:\n", path)
		for _, lib := range disallowed {
			fmt.Fprintf(os.Stderr, "  %s\n", lib)
		}
		os.Exit(1)
	}

	fmt.Printf("check_macho.go: PASS (%s: darwin/arm64, %d allowed system dylibs)\n", path, len(libs))
}
