//go:build ignore

// Package main implements a structural context compiler for the AutoChamados repository.
// Usage: go run tools/context_builder.go
package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Global exclusion list configured specifically for the AutoChamados architecture
var ignoreList = []string{
	".git",
	".go_tmp",
	"data",               // Runtime BadgerDB storage, state files, and operational logs
	"badger",             // Embedded BadgerDB binary files
	"tests",              // Manual lab experiments
	"config.json",        // Prevent leaking real credentials/tokens into context dumps
	"processed.json",     // Legacy runtime cache
	"context_output.txt", // Avoid infinite recursion
	"context_builder.go", // Ignore the builder script itself
}

func main() {
	outputFile := "context_output.txt"

	out, err := os.Create(outputFile)
	if err != nil {
		fmt.Printf("Error creating context output file: %v\n", err)
		return
	}
	defer out.Close()

	fmt.Println("🔍 Compiling AutoChamados Structural Blueprint...")

	// 1. Generate visual folder structure map
	out.WriteString("==================================================\n")
	out.WriteString("AUTOCHAMADOS PROJECT ARCHITECTURE STRUCTURE MAP\n")
	out.WriteString("==================================================\n\n")

	err = filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if shouldIgnore(path, d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		depth := strings.Count(filepath.ToSlash(path), "/")
		indent := strings.Repeat("  ", depth)
		out.WriteString(fmt.Sprintf("%s|- %s\n", indent, d.Name()))
		return nil
	})
	if err != nil {
		fmt.Printf("Error walking directory structure: %v\n", err)
		return
	}

	out.WriteString("\n==================================================\n")
	out.WriteString("SOURCE LOGIC FILES CONTENT STREAM\n")
	out.WriteString("==================================================\n\n")

	// 2. Scan and stream valid file content blocks
	err = filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if shouldIgnore(path, d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if !d.IsDir() {
			ext := strings.ToLower(filepath.Ext(path))
			// Include source files, manifests, docs, and sanitized config examples
			if ext == ".go" || ext == ".mod" || ext == ".sum" || ext == ".yaml" || ext == ".md" || strings.HasSuffix(strings.ToLower(d.Name()), ".example.json") {
				fmt.Printf("📦 Streaming file chunk: %s\n", path)

				out.WriteString(fmt.Sprintf("--- START OF FILE REFERENCE: %s ---\n", filepath.ToSlash(path)))

				content, err := os.ReadFile(path)
				if err != nil {
					out.WriteString(fmt.Sprintf("// File system error reading chunk: %v\n", err))
				} else {
					out.WriteString(string(content))
				}

				out.WriteString(fmt.Sprintf("\n--- END OF FILE REFERENCE: %s ---\n\n", filepath.ToSlash(path)))
			}
		}
		return nil
	})

	if err != nil {
		fmt.Printf("Fatal error generating operational context package: %v\n", err)
		return
	}

	fmt.Printf("\n✨ Operational Context Assembled! Ready to be sent. Target path: %s\n", outputFile)
}

// shouldIgnore normalizes paths to filter runtime artifacts, binaries, and sensitive files
func shouldIgnore(path string, baseName string) bool {
	normalizedPath := strings.ToLower(filepath.ToSlash(path))
	lowerBase := strings.ToLower(baseName)

	if strings.HasSuffix(normalizedPath, ".exe") || strings.HasSuffix(normalizedPath, ".db") || strings.HasSuffix(normalizedPath, ".log") {
		return true
	}

	for _, ignore := range ignoreList {
		lowerIgnore := strings.ToLower(ignore)
		if lowerBase == lowerIgnore || strings.Contains(normalizedPath, "/"+lowerIgnore+"/") || strings.HasPrefix(normalizedPath, lowerIgnore+"/") {
			return true
		}
	}
	return false
}
