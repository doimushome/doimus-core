package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"github.com/doimus/backend/internal/registry"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: schema-lint <config.schema.json|directory> [path...]")
		os.Exit(2)
	}

	paths := []string{}
	for _, arg := range os.Args[1:] {
		info, err := os.Stat(arg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", arg, err)
			os.Exit(2)
		}
		if !info.IsDir() {
			paths = append(paths, arg)
			continue
		}
		err = filepath.WalkDir(arg, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() && entry.Name() == "config.schema.json" {
				paths = append(paths, path)
			}
			return nil
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", arg, err)
			os.Exit(2)
		}
	}
	if len(paths) == 0 {
		fmt.Fprintln(os.Stderr, "no config.schema.json files found")
		os.Exit(2)
	}
	sort.Strings(paths)

	failed := false
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			failed = true
			continue
		}
		issues, err := registry.LintConfigSchema(raw)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			failed = true
			continue
		}
		for _, issue := range issues {
			fmt.Printf("%s:%s: %s: %s\n", path, issue.Path, issue.Code, issue.Message)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
	fmt.Printf("%d schema(s) clean\n", len(paths))
}
