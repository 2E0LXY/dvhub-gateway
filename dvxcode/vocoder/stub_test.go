//go:build !dmrvocoder

package vocoder

import (
	"errors"
	"testing"

	"github.com/2E0LXY/dvxcode/ambe"
)

func TestUnavailable(t *testing.T) {
	if Available() {
		t.Fatal("must be unavailable without tag")
	}
	if _, err := NewEncoder(ambe.DMR); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}
