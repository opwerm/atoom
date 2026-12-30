package main

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
)

// A library may not require a block. The named exceptions are libraries that are clients of a block's contract (records 0083, section
// 3, and 0092): each may require the module of one block, and may import of it the generated client alone, never the block's code.
var clientExceptions = map[string]string{
	"key/sealed":  "blocks/seal",
	"key/service": "blocks/seal",
}

// generatedDir holds the generated code of a library: messages and the Connect client.
const generatedDir = "gen"

// checkClientExceptions reads the imports of every Go file of each library that has an exception, its test files too, and reports an import
// of its block that is not below the block's generated code. A library that the tree does not have is not an error: checkAll reports a
// requirement that does not exist.
func checkClientExceptions(root string, exceptions map[string]string) ([]string, error) {
	var out []string
	for dir, block := range exceptions {
		top := filepath.Join(root, filepath.FromSlash(dir))
		blockPath := modulePrefix + block
		err := filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p == top {
					return filepath.SkipAll
				}
				return err
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly)
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			for _, spec := range f.Imports {
				imported, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return fmt.Errorf("%s: %w", p, err)
				}
				if imported != blockPath && !strings.HasPrefix(imported, blockPath+"/") {
					continue
				}
				if !strings.HasPrefix(imported, blockPath+"/"+generatedDir+"/") {
					out = append(out, fmt.Sprintf("%s: imports %s: %s may require %s for its generated client only, never for the block's code",
						filepath.ToSlash(rel), imported, dir, block))
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
