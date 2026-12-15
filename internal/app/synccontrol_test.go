// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/sync"
)

// gateStubProvider is a minimal storage.Provider; the
// recursive variant adds ListRecursive.
type gateStubProvider struct{}

func (gateStubProvider) List(context.Context, string) ([]domain.Node, error) { return nil, nil }
func (gateStubProvider) Stat(context.Context, string) (domain.Node, error) {
	return domain.Node{}, nil
}
func (gateStubProvider) OpenRead(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (gateStubProvider) Upload(context.Context, string, io.Reader, int64) (domain.Node, error) {
	return domain.Node{}, nil
}
func (gateStubProvider) Mkdir(context.Context, string) error          { return nil }
func (gateStubProvider) Rename(context.Context, string, string) error { return nil }
func (gateStubProvider) Delete(context.Context, string) error         { return nil }
func (gateStubProvider) Caps() domain.Caps                            { return domain.Caps{} }

type gateRecursiveProvider struct{ gateStubProvider }

func (gateRecursiveProvider) ListRecursive(context.Context, string) ([]domain.Node, error) {
	return []domain.Node{{Path: "/a.txt", Name: "a.txt", Size: 1}}, nil
}

// TestGatedProviderForwardsRecursiveList (v0.72.62): the scan
// only ever sees the gated wrapper, so it must forward
// RecursiveLister — hiding it would silently keep every scan
// on the per-folder walk. A non-recursive inner driver
// reports ErrNotImplemented, which the scan treats as
// "fall back to the walk".
func TestGatedProviderForwardsRecursiveList(t *testing.T) {
	g := gatedProvider{Provider: gateRecursiveProvider{}, gate: sync.NewPauseGate()}
	nodes, err := g.ListRecursive(context.Background(), "photos")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Path != "/a.txt" {
		t.Fatalf("nodes = %v, want the inner listing", nodes)
	}

	g2 := gatedProvider{Provider: gateStubProvider{}, gate: sync.NewPauseGate()}
	if _, err := g2.ListRecursive(context.Background(), "photos"); !errors.Is(err, storage.ErrNotImplemented) {
		t.Fatalf("err = %v, want ErrNotImplemented", err)
	}
}
