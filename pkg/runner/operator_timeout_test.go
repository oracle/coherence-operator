// Copyright (c) 2027, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

package runner

import "testing"

func TestParseOperatorTimeout(t *testing.T) {
	for _, value := range []string{"0", "-1", "not-a-number"} {
		if got, err := parseOperatorTimeout(value); err == nil {
			t.Errorf("parseOperatorTimeout(%q) = %d, want error", value, got)
		}
	}
	got, err := parseOperatorTimeout("30")
	if err != nil {
		t.Fatalf("parseOperatorTimeout(%q) returned error: %v", "30", err)
	}
	if got != 30 {
		t.Errorf("parseOperatorTimeout(%q) = %d, want 30", "30", got)
	}
}
