package agentconvex

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// The Convex schema and functions this package expects, prepped in
// go-lib and embedded so a project can extract the exact files the
// adapter was tested against instead of copying them by hand from a
// repository checkout.
//
//go:embed template/schema.ts template/agentMemory.ts
var templateFS embed.FS

// TemplateFiles returns the prepped Convex files by name
// ("schema.ts", "agentMemory.ts"), for projects that would rather
// write them out themselves.
func TemplateFiles() map[string][]byte {
	entries, _ := templateFS.ReadDir("template")
	files := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		content, _ := templateFS.ReadFile("template/" + entry.Name())
		files[entry.Name()] = content
	}
	return files
}

// WriteTemplate extracts the prepped Convex schema and functions into
// dir (a project's convex/ directory), creating it if needed. It
// refuses to overwrite existing files: a project with its own
// schema.ts must merge the agentMessages table by hand (see the
// comment in the template), and an existing agentMemory.ts is the
// project's to keep or delete first.
//
// After extraction, deploy with the project's own Convex CLI
// (npx convex deploy); that step needs the project's Convex auth and
// cannot be done from go-lib.
func WriteTemplate(dir string) error {
	files := TemplateFiles()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return fmt.Errorf("agent convex memory: %s already exists; merge the template by hand or remove it first", filepath.Join(dir, name))
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o644); err != nil {
			return err
		}
	}
	return nil
}
