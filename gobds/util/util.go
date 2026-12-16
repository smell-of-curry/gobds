// Package util provides general utility functions for the GoBDS proxy.
package util

import (
	"github.com/tailscale/hujson"
)

// ParseCommentedJSON ...
func ParseCommentedJSON(b []byte) ([]byte, error) {
	ast, err := hujson.Parse(b)
	if err != nil {
		return b, err
	}
	ast.Standardize()
	return ast.Pack(), nil
}
