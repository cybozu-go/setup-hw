package cmd

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/cybozu-go/setup-hw/redfish"
)

func TestLogger(t *testing.T) {
	t.Parallel()

	logger := logger{}
	logger.Println("this should not fail", 42)
}

func setupExporterTest(t *testing.T, listenAddress string) (redfish.RuleGetter, redfish.Client) {
	t.Helper()

	saved := opts
	t.Cleanup(func() { opts = saved })
	opts.listenAddress = listenAddress
	opts.interval = 1

	rule, ok := redfish.Rules["qemu.yml"]
	if !ok {
		t.Fatal("qemu.yml rule not found")
	}
	ruleGetter := func(context.Context) (*redfish.CollectRule, error) {
		return rule, nil
	}
	client := redfish.NewMockClient(filepath.Join(t.TempDir(), "not-exist.json"))
	return ruleGetter, client
}

func TestStartExporterListenError(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	ruleGetter, client := setupExporterTest(t, l.Addr().String())

	// The listen failure must stop the collector before the parent timeout,
	// rather than relying on that timeout to unblock startExporter.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	if err := startExporter(ctx, ruleGetter, client); err == nil {
		t.Fatal("startExporter should fail when the address is in use")
	}
	if ctx.Err() != nil {
		t.Fatal("startExporter did not stop before the parent context expired:", ctx.Err())
	}
}

func TestStartExporterShutdown(t *testing.T) {
	ruleGetter, client := setupExporterTest(t, "127.0.0.1:0")

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	if err := startExporter(ctx, ruleGetter, client); err != nil {
		t.Fatal("startExporter should return nil on context cancellation:", err)
	}
}
