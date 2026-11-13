package examples

import (
	"embed"
	"fmt"
	"io/fs"
)

//go:embed all:laravel all:spa all:go
var embeddedExamples embed.FS

// SubFS returns the embedded example filesystem rooted at examples/<appType>.
func SubFS(appType string) fs.FS {
	sub, err := fs.Sub(embeddedExamples, appType)
	if err != nil {
		panic(fmt.Sprintf("missing embedded examples for %q: %v", appType, err))
	}
	return sub
}
