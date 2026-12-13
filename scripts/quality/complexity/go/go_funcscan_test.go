package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalDeclarationIdentity(t *testing.T) {
	const source = `package sample
func limit() int {
	// %s
	var ceiling = %d
	return ceiling
}
`
	path := filepath.Join(t.TempDir(), "sample.go")
	hash := func(comment string, value int) string {
		t.Helper()
		code := fmt.Sprintf(source, comment, value)
		if err := os.WriteFile(path, []byte(code), 0o600); err != nil {
			t.Fatal(err)
		}
		result := scanFile(path)
		if !result.ParseOK || len(result.Functions) != 1 {
			t.Fatalf("unexpected scan result: %+v", result)
		}
		return result.Functions[0].BodySHA256
	}

	original := hash("Maximum batch size.", 10)
	if hash("Bound memory use per batch.", 10) != original {
		t.Error("local declaration comment changed the function identity")
	}
	if hash("Maximum batch size.", 11) == original {
		t.Error("changed initializer retained the function identity")
	}
}
