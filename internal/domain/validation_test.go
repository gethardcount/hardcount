package domain

import (
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/errs"
)

// MaxLen counts characters, not bytes: 255 two-byte letters pass and a
// 256th is refused (#1556).
func TestMaxLen_CountsCharacters(t *testing.T) {
	if err := MaxLen("name", strings.Repeat("é", 255), 255); err != nil {
		t.Errorf("255 characters (510 bytes): %v, want accepted", err)
	}
	if err := MaxLen("name", strings.Repeat("é", 256), 255); errs.Field(err) != "name" {
		t.Errorf("256 characters: err = %v, want refused on name", err)
	}
}
