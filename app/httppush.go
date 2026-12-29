package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"

	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

// go-git sends a push over HTTP from a buffer holding the whole request, pack
// included. For a big push pickle writes the pack to a file instead, gives
// go-git a request without one, and packTransport appends the file to it on
// its way out.

type packFileKey struct{}

// withPackFile makes the push request sent with the returned context end with
// the pack at path.
func withPackFile(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, packFileKey{}, path)
}

type packTransport struct{ http.RoundTripper }

func (t packTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	path, ok := req.Context().Value(packFileKey{}).(string)
	if !ok || req.Method != http.MethodPost || req.Body == nil {
		return t.RoundTripper.RoundTrip(req)
	}
	head, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	req = req.Clone(req.Context())
	req.ContentLength = int64(len(head)) + fi.Size()
	req.GetBody = func() (io.ReadCloser, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		return struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(head), f), f}, nil
	}
	if req.Body, err = req.GetBody(); err != nil {
		return nil, err
	}
	return t.RoundTripper.RoundTrip(req)
}

func init() {
	c := githttp.NewClient(&http.Client{Transport: packTransport{http.DefaultTransport}})
	gitclient.InstallProtocol("http", c)
	gitclient.InstallProtocol("https", c)
}
