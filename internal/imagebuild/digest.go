// Package imagebuild hashes and builds container images from a local folder. It
// never touches a cluster, so hashing is safe to run while planning.
package imagebuild

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/distribution/reference"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

const (
	// DefaultDockerfile is used when a spec does not name one.
	DefaultDockerfile = "Dockerfile"

	ignoreFile     = ".dockerignore"
	tagLength      = 16
	executableBits = 0o111
)

// Spec describes one image build. A relative Dockerfile is inside SrcPath.
type Spec struct {
	SrcPath    string
	Dockerfile string
	BuildArgs  map[string]string
	Target     string
}

func (s Spec) dockerfilePath() string {
	file := s.Dockerfile
	if file == "" {
		file = DefaultDockerfile
	}
	if filepath.IsAbs(file) {
		return file
	}
	return filepath.Join(s.SrcPath, file)
}

// Tag returns the image tag for a digest from Digest.
func Tag(digest string) string {
	return digest[:min(len(digest), tagLength)]
}

// CheckName accepts an image name without a tag or digest, because the tag
// always comes from the source.
func CheckName(name string) error {
	ref, err := reference.ParseNormalizedNamed(name)
	if err != nil {
		return fmt.Errorf("invalid image name %q: %w", name, err)
	}
	if !reference.IsNameOnly(ref) {
		return fmt.Errorf("image name %q must not include a tag or digest: the tag is computed from the source", name)
	}
	return nil
}

// Digest hashes everything that decides what a build produces: the Dockerfile,
// build arguments, target, and every file sent to the builder, honoring
// .dockerignore. Base images are not included, so pin them in the Dockerfile.
func Digest(spec Spec) (string, error) {
	info, err := os.Stat(spec.SrcPath)
	if err != nil {
		return "", fmt.Errorf("read source folder: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("source path %s is not a folder", spec.SrcPath)
	}

	total := sha256.New()
	dockerfile, err := fileSum(spec.dockerfilePath())
	if err != nil {
		return "", fmt.Errorf("read Dockerfile: %w", err)
	}
	if err := writeFields(total, "dockerfile", dockerfile, "target", spec.Target); err != nil {
		return "", err
	}

	names := make([]string, 0, len(spec.BuildArgs))
	for name := range spec.BuildArgs {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := writeFields(total, "arg", name, spec.BuildArgs[name]); err != nil {
			return "", err
		}
	}

	if err := hashContext(total, spec); err != nil {
		return "", fmt.Errorf("read source folder %s: %w", spec.SrcPath, err)
	}
	return hex.EncodeToString(total.Sum(nil)), nil
}

func hashContext(total hash.Hash, spec Spec) error {
	matcher, err := ignoreMatcher(spec)
	if err != nil {
		return err
	}

	return filepath.WalkDir(spec.SrcPath, func(file string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(spec.SrcPath, file)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		ignored, err := matcher.MatchesOrParentMatches(relative)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if ignored && !matcher.Exclusions() {
				return filepath.SkipDir
			}
			return nil
		}
		if ignored {
			return nil
		}
		return hashEntry(total, file, filepath.ToSlash(relative), entry)
	})
}

func hashEntry(total hash.Hash, file, relative string, entry fs.DirEntry) error {
	if entry.Type()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(file)
		if err != nil {
			return err
		}
		return writeFields(total, "link", relative, target)
	}
	if !entry.Type().IsRegular() {
		return nil
	}

	info, err := entry.Info()
	if err != nil {
		return err
	}
	kind := "file"
	if info.Mode().Perm()&executableBits != 0 {
		kind = "executable"
	}
	sum, err := fileSum(file)
	if err != nil {
		return err
	}
	return writeFields(total, kind, relative, sum)
}

// ignoreMatcher follows Docker: an ignore file named after the Dockerfile wins
// over the one in the source folder.
func ignoreMatcher(spec Spec) (*patternmatcher.PatternMatcher, error) {
	for _, path := range []string{
		spec.dockerfilePath() + ignoreFile,
		filepath.Join(spec.SrcPath, ignoreFile),
	} {
		patterns, err := readPatterns(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		return patternmatcher.New(patterns)
	}
	return patternmatcher.New(nil)
}

func readPatterns(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return ignorefile.ReadAll(file)
}

func fileSum(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()

	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// writeFields length-prefixes each field, so different fields can never join
// into the same bytes.
func writeFields(w io.Writer, fields ...string) error {
	for _, field := range fields {
		if _, err := fmt.Fprintf(w, "%d:%s", len(field), field); err != nil {
			return fmt.Errorf("hash source: %w", err)
		}
	}
	return nil
}
