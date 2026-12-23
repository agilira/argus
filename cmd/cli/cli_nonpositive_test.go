// Tests for non-positive numeric flags that used to panic the CLI.
//
// Copyright (c) 2025 AGILira - A. Giordano
// Series: an AGILira fragment
// SPDX-License-Identifier: MPL-2.0

package cli

import "testing"

// runRecovering runs the CLI and reports a panic as a test failure
// instead of crashing the test binary.
func runRecovering(t *testing.T, args ...string) (err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("argus %v panicked: %v", args, r)
		}
	}()
	return NewManager().Run(args)
}

// time.NewTicker panics on a zero or negative interval, so watch must
// reject it before it gets there.
func TestWatch_NonPositiveInterval_ReturnsError(t *testing.T) {
	for _, interval := range []string{"0s", "0", "-5s", "0d"} {
		t.Run(interval, func(t *testing.T) {
			if err := runRecovering(t, "watch", "config.json", "--interval="+interval); err == nil {
				t.Errorf("expected an error for --interval=%s, got nil", interval)
			}
		})
	}
}

// With zero iterations the average is duration/0, an integer division by zero.
func TestBenchmark_NonPositiveIterations_ReturnsError(t *testing.T) {
	for _, iterations := range []string{"0", "-1"} {
		t.Run(iterations, func(t *testing.T) {
			if err := runRecovering(t, "benchmark", "--iterations="+iterations); err == nil {
				t.Errorf("expected an error for --iterations=%s, got nil", iterations)
			}
		})
	}
}
