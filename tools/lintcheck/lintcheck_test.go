package main

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestGroupSignal(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), groupSignal, "m/internal/procgroup", "m/user")
}

func TestShimImports(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), shimImports, "m/internal/shim", "m/internal/shim/sub", "m/internal/shim/explore")
}
