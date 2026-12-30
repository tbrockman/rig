package apfs

import (
	"reflect"
	"strings"
	"testing"
)

// The assertions Lima's tests use (gotest.tools), as far as they use them.

func nilError(t *testing.T, err error, msg ...any) {
	t.Helper()
	if err != nil {
		t.Fatal(append([]any{err}, msg...)...)
	}
}

func equal(t *testing.T, got, want any, msg ...any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatal(append([]any{"got", got, "want", want}, msg...)...)
	}
}

func errorContains(t *testing.T, err error, want string, msg ...any) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatal(append([]any{"error", err, "does not contain", want}, msg...)...)
	}
}

func check(t *testing.T, cond bool, msg ...any) {
	t.Helper()
	if !cond {
		t.Fatal(append([]any{"assertion failed"}, msg...)...)
	}
}
