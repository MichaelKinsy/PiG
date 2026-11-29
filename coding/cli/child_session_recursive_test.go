package cli

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/MichaelKinsy/PiG/coding/extension/host/subprocess"
	sdk "github.com/MichaelKinsy/PiG/extensions/sdk"
)

type recursiveFusedStub struct {
	mu           sync.Mutex
	loadedDepths []int
	maxDepths    []int
	grandchildOK bool
	limitErr     string
}

func (r *recursiveFusedStub) FusedServe(cfg subprocess.ExtConfig) (func(net.Conn) error, bool) {
	if cfg.Name != "recursivetest" {
		return nil, false
	}
	return func(conn net.Conn) error {
		defer func() { _ = conn.Close() }()
		return sdk.ServeFactory(conn, func() *sdk.Extension {
			ext := sdk.New("recursivetest")
			ext.OnLoaded(func(ctx sdk.Context) {
				depth, maxDepth := ctx.ChildSessionDepth()
				r.mu.Lock()
				r.loadedDepths = append(r.loadedDepths, depth)
				r.maxDepths = append(r.maxDepths, maxDepth)
				r.mu.Unlock()
			})
			ext.OnEvent(sdk.EventSessionStart, func(ctx sdk.Context, _ map[string]any) (any, error) {
				depth, _ := ctx.ChildSessionDepth()
				switch depth {
				case 1:
					// Depth 1 creates depth 2 (grandchild) with the same fused member and binds its extensions.
					child, err := ctx.CreateAgentSession(sdk.CreateAgentSessionOptions{
						InMemory: true,
						Resources: sdk.ResourceOptions{
							NoExtensions:             true,
							AdditionalExtensionPaths: []string{"builtin:recursivetest"},
						},
					})
					if err != nil {
						r.mu.Lock()
						r.limitErr = "depth-1 create failed: " + err.Error()
						r.mu.Unlock()
						return nil, nil
					}
					defer child.Dispose()
					if err := child.BindExtensions(); err != nil {
						r.mu.Lock()
						r.limitErr = "depth-2 bind failed: " + err.Error()
						r.mu.Unlock()
						return nil, nil
					}
					r.mu.Lock()
					r.grandchildOK = true
					r.mu.Unlock()
				case 2:
					// Depth 2 hits maxDepth=2 and must fail with ChildSessionMaxDepthMessage.
					_, err := ctx.CreateAgentSession(sdk.CreateAgentSessionOptions{
						InMemory:  true,
						Resources: sdk.ResourceOptions{NoExtensions: true},
					})
					r.mu.Lock()
					if err != nil {
						r.limitErr = err.Error()
					}
					r.mu.Unlock()
				}
				return nil, nil
			})
			return ext
		})
	}, true
}

func TestRecursiveChildSessionDepthAndLimit(t *testing.T) {
	parent := fusedTestParent(t)
	stub := &recursiveFusedStub{}
	subprocess.SetFusedResolver(stub)
	t.Cleanup(func() { subprocess.SetFusedResolver(nil) })

	child, err := newChildSession(context.Background(), parent, subprocess.ChildSessionRequest{
		InMemory: true,
		Depth:    1,
		MaxDepth: 2,
		Resources: &subprocess.ChildSessionResources{
			NoExtensions:             true,
			AdditionalExtensionPaths: []string{"builtin:recursivetest"},
		},
	})
	if err != nil {
		t.Fatalf("newChildSession(depth=1): %v", err)
	}
	if err := child.BindExtensions(t.Context()); err != nil {
		child.Close()
		t.Fatalf("child.BindExtensions: %v", err)
	}
	// Close tears down depth 1 (and any remaining depth 2 children) cleanly without deadlock.
	child.Close()

	stub.mu.Lock()
	defer stub.mu.Unlock()
	if !stub.grandchildOK {
		t.Fatalf("depth-1 extension did not create depth-2 grandchild (depths=%v, maxDepths=%v, err=%q)", stub.loadedDepths, stub.maxDepths, stub.limitErr)
	}
	if !strings.Contains(stub.limitErr, subprocess.ChildSessionMaxDepthMessage) {
		t.Fatalf("depth-2 create error = %q, want %q", stub.limitErr, subprocess.ChildSessionMaxDepthMessage)
	}
	if len(stub.loadedDepths) != 2 || stub.loadedDepths[0] != 1 || stub.loadedDepths[1] != 2 {
		t.Fatalf("observed depths = %v, want [1 2]", stub.loadedDepths)
	}
	if len(stub.maxDepths) != 2 || stub.maxDepths[0] != 2 || stub.maxDepths[1] != 2 {
		t.Fatalf("observed maxDepths = %v, want [2 2]", stub.maxDepths)
	}
}
