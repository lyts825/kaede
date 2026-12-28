// Package input reads bounded source snapshots for KCC's command-line drivers.
// The checker itself accepts only in-memory translation units.
package input

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/kcc"
)

// ReadFile includes one extra byte so KCC can reject oversized input without
// parsing a truncated translation unit. The caller checks for a regular file.
func ReadFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, kcc.MaxSourceBytes+1))
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	return data, nil
}

// Program uses each file's extension, except for an explicit single-file
// language override. In particular, .c is C and .C is C++.
func Program(ctx context.Context, names []string, language string) ([]kcc.Source, error) {
	var sources []kcc.Source
	total := 0
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path, err := filepath.Abs(name)
		if err != nil {
			return nil, err
		}
		ext := filepath.Ext(path)
		switch strings.ToLower(ext) {
		case ".c", ".cc", ".cpp", ".cxx", ".c++":
		default:
			return nil, fmt.Errorf("USAGE: cannot check %q: provide C/C++ source files", path)
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("USAGE: input must be a regular file: %q", path)
		}
		data, err := ReadFile(path)
		if err != nil {
			return nil, err
		}
		cpp := ext != ".c"
		if len(names) == 1 && language != "" {
			cpp = language == "c++"
		}
		sources = append(sources, kcc.Source{Name: path, Data: data, CPP: cpp})
		total += len(data)
		// Pass the first excessive input to CheckProgram for its diagnostic.
		if len(data) > kcc.MaxSourceBytes || total > kcc.MaxProgramBytes || len(sources) > kcc.MaxProgramSources {
			break
		}
	}
	return sources, nil
}
