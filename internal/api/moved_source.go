package api

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/bragibooks/bragibooks/internal/audio"
)

type movedSourceProvenance struct {
	Root     string             `json:"root"`
	Relative string             `json:"relative"`
	Identity audio.FileIdentity `json:"identity"`
}

// verifyMovedSource validates the rooted, no-follow path and its saved identity.
func verifyMovedSource(p movedSourceProvenance) (string, audio.FileIdentity, error) {
	rootPath := p.Root
	rawRelative := p.Relative
	if rootPath == "" || rawRelative == "" || !filepath.IsLocal(rawRelative) {
		return "", audio.FileIdentity{}, errors.New("invalid moved-source root or relative path")
	}
	rel := filepath.Clean(rawRelative)
	if rel == "." || filepath.IsAbs(rel) {
		return "", audio.FileIdentity{}, errors.New("invalid moved-source root or relative path")
	}
	canonical, err := filepath.EvalSymlinks(rootPath)
	if err != nil || !filepath.IsAbs(canonical) {
		return "", audio.FileIdentity{}, errors.New("moved-source root is unavailable")
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return "", audio.FileIdentity{}, err
	}
	defer root.Close()
	parts := strings.Split(rel, string(filepath.Separator))
	parent := ""
	for _, part := range parts[:len(parts)-1] {
		if parent == "" {
			parent = part
		} else {
			parent = filepath.Join(parent, part)
		}
		parentInfo, parentErr := root.Lstat(parent)
		if parentErr != nil || !parentInfo.IsDir() || parentInfo.Mode()&os.ModeSymlink != 0 {
			return "", audio.FileIdentity{}, errors.New("moved-source parent is missing or is not a no-follow directory")
		}
	}
	fi, err := root.Lstat(rel)
	if err != nil || !fi.Mode().IsRegular() {
		return "", audio.FileIdentity{}, errors.New("moved source is missing or is not a regular no-follow file")
	}
	identity, ok := audio.FileIdentityFor(filepath.Join(canonical, rel), fi)
	if !ok {
		return "", audio.FileIdentity{}, errors.New("moved-source identity is unavailable")
	}
	if p.Identity != (audio.FileIdentity{}) && !p.Identity.Equal(identity) {
		return "", audio.FileIdentity{}, errors.New("moved source changed since it was recorded")
	}
	return filepath.Join(canonical, rel), identity, nil
}

// movedProvenanceForJob resolves current and path-only branch-era provenance.
func movedProvenanceForJob(args jobArgs) (*movedSourceProvenance, string, error) {
	if args.MovedSource != nil {
		p := *args.MovedSource
		if p.Identity == (audio.FileIdentity{}) {
			return nil, "", errors.New("moved-source identity is missing")
		}
		path, identity, err := verifyMovedSource(p)
		if err != nil {
			return nil, "", err
		}
		p.Identity = identity
		return &p, path, nil
	}
	if args.MovedSourcePath != "" {
		legacy, path, err := legacyMovedProvenance(args)
		if err == nil {
			return legacy, path, nil
		}
		if args.ReprocessInput == nil {
			return nil, "", err
		}
	}
	if args.ReprocessInput != nil {
		p := *args.ReprocessInput
		if p.Identity == (audio.FileIdentity{}) {
			return nil, "", errors.New("reprocess input identity is missing")
		}
		path, identity, err := verifyMovedSource(p)
		if err != nil {
			return nil, "", err
		}
		if len(args.SrcPaths) != 1 || filepath.Clean(path) != filepath.Clean(args.SrcPaths[0]) {
			return nil, "", errors.New("reprocess input provenance does not match the frozen source path")
		}
		p.Identity = identity
		return &p, path, nil
	}
	return nil, "", nil
}

func legacyMovedProvenance(args jobArgs) (*movedSourceProvenance, string, error) {
	legacy := args.MovedSourcePath
	if legacy == "" || len(args.SrcPaths) != 1 {
		return nil, "", nil
	}
	rootPath := args.OutputDir
	if rootPath == "" {
		return nil, "", errors.New("legacy moved-source record has no frozen root")
	}
	canonical, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return nil, "", errors.New("legacy moved-source root is unavailable")
	}
	abs, err := filepath.Abs(legacy)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(canonical, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "", errors.New("legacy moved source is outside its frozen root")
	}
	p := movedSourceProvenance{Root: canonical, Relative: rel}
	path, identity, err := verifyMovedSource(p)
	if err != nil {
		return nil, "", err
	}
	p.Identity = identity
	return &p, path, nil
}
