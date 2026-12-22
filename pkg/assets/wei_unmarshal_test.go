package assets

import (
	"strings"
	"testing"
)

func TestWeiUnmarshalTextFractionalWithoutSuffixError(t *testing.T) {
	var w Wei
	err := w.UnmarshalText([]byte("1.5"))
	if err == nil {
		t.Fatalf("expected error for fractional wei without suffix, got nil")
	}
	if strings.Contains(err.Error(), "%!w(<nil>)") {
		t.Fatalf("error contains malformed nil verb: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "maximum precision is wei") {
		t.Fatalf("unexpected error message: %q", err.Error())
	}
}
