package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"casttrace.io/api/internal/s3"
)

// Source is where a PodcastData tree lives: an S3 prefix (the real data store) or a local folder.
type Source interface {
	Name() string
	// Shows lists the top-level show folders.
	Shows(ctx context.Context) ([]string, error)
	// Read returns one file (rel is relative to the show folder); fs.ErrNotExist when it is missing.
	Read(ctx context.Context, show, rel string) ([]byte, error)
	// List returns the files directly inside show/dir, each with a tag that changes when the file does.
	List(ctx context.Context, show, dir string) ([]File, error)
}

// File is one listed file. Path is relative to the show folder ("audio_pipeline/metadata/0001.json").
type File struct {
	Path string
	Tag  string // S3 ETag, or size+mtime for a local file
}

// OpenSource returns an S3 source for "s3://bucket/prefix" and a folder source for anything else.
func OpenSource(spec string) (Source, error) {
	if strings.HasPrefix(spec, "s3://") {
		bucket, prefix, err := s3.ParseURL(spec)
		if err != nil {
			return nil, err
		}
		c, err := s3.New(bucket)
		if err != nil {
			return nil, err
		}
		return &S3Source{Client: c, Prefix: prefix}, nil
	}
	if st, err := os.Stat(spec); err != nil {
		return nil, err
	} else if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", spec)
	}
	return DirSource(spec), nil
}

// --- local folder ---------------------------------------------------------------------------------

// DirSource reads a PodcastData folder on disk.
type DirSource string

func (d DirSource) Name() string { return string(d) }

func (d DirSource) Shows(ctx context.Context) ([]string, error) {
	entries, err := os.ReadDir(string(d))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func (d DirSource) Read(ctx context.Context, show, rel string) ([]byte, error) {
	return os.ReadFile(filepath.Join(string(d), show, filepath.FromSlash(rel)))
}

func (d DirSource) List(ctx context.Context, show, dir string) ([]File, error) {
	entries, err := os.ReadDir(filepath.Join(string(d), show, filepath.FromSlash(dir)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []File
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, File{Path: dir + "/" + e.Name(), Tag: fmt.Sprintf("%d-%d", info.Size(), info.ModTime().UnixNano())})
	}
	return out, nil
}

// --- S3 -------------------------------------------------------------------------------------------

// S3Source reads PodcastData from an S3 prefix such as s3://casttrace.io-bucket/casttrace/PodcastData.
type S3Source struct {
	Client *s3.Client
	Prefix string // "casttrace/PodcastData/"
}

func (s *S3Source) Name() string { return "s3://" + s.Client.Bucket + "/" + s.Prefix }

func (s *S3Source) Shows(ctx context.Context) ([]string, error) {
	_, dirs, err := s.Client.List(ctx, s.Prefix, "/")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range dirs {
		if name := strings.TrimSuffix(strings.TrimPrefix(d, s.Prefix), "/"); name != "" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *S3Source) Read(ctx context.Context, show, rel string) ([]byte, error) {
	b, _, err := s.Client.Get(ctx, s.Prefix+show+"/"+rel)
	if errors.Is(err, s3.ErrNotFound) {
		return nil, fs.ErrNotExist
	}
	return b, err
}

func (s *S3Source) List(ctx context.Context, show, dir string) ([]File, error) {
	base := s.Prefix + show + "/"
	objs, _, err := s.Client.List(ctx, base+dir+"/", "/")
	if err != nil {
		return nil, err
	}
	out := make([]File, 0, len(objs))
	for _, o := range objs {
		out = append(out, File{Path: strings.TrimPrefix(o.Key, base), Tag: o.ETag})
	}
	return out, nil
}
