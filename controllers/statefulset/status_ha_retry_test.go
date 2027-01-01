// Copyright (c) 2027, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

package statefulset

import (
	"testing"
	"time"
)

func TestParseStatusHaRetry(t *testing.T) {
	for _, value := range []string{"0s", "-5s", "not-a-duration"} {
		if got, err := parseStatusHaRetry(value); err == nil {
			t.Errorf("parseStatusHaRetry(%q) = %s, want error", value, got)
		}
	}
	got, err := parseStatusHaRetry("30s")
	if err != nil {
		t.Fatalf("parseStatusHaRetry(%q) returned error: %v", "30s", err)
	}
	if got != 30*time.Second {
		t.Errorf("parseStatusHaRetry(%q) = %s, want 30s", "30s", got)
	}
}
