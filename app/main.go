// pickle watches every readable Kubernetes object and keeps its applicable,
// normalized YAML in a Git repository: reverse GitOps for configuration.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// version is set at build time (-X main.version=...).
var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "decrypt" {
		os.Exit(runDecrypt(os.Args[2:], os.Stdout, os.Stderr))
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	cfg, err := loadConfig()
	if err != nil {
		fatal("config", err)
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel})))
	applyMemoryLimit()
	setDropDelay(cfg.PageCacheDropDelay)

	rc, err := restConfig()
	if err != nil {
		fatal("kubernetes config", err)
	}
	rc.QPS = cfg.QPS
	rc.Burst = cfg.Burst
	rc.UserAgent = "pickle"
	for _, d := range cfg.Deprecated {
		slog.Warn(d)
	}

	dyn, err := dynamic.NewForConfig(rc)
	if err != nil {
		fatal("dynamic client", err)
	}
	disco, err := newAPIDiscovery(rc)
	if err != nil {
		fatal("discovery client", err)
	}
	meta, err := metadata.NewForConfig(rc)
	if err != nil {
		fatal("metadata client", err)
	}

	m := newMetrics(cfg.Cluster)
	m.jar = newJarStats(cfg.TopObjects)
	if cfg.Encrypter != nil {
		m.secretEncryption.Store(1)
	}
	go serveMetrics(cfg.MetricsAddr, m)

	if strings.HasPrefix(cfg.GitURL, "http://") {
		slog.Warn("PICKLE_GIT_URL is plain http://: everything pickle mirrors crosses the network unencrypted; use https:// or ssh")
	}
	store, err := openGitStore(cfg)
	if err != nil {
		fatal("git", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	e, err := newEngine(cfg, dyn, disco, store, m)
	if err != nil {
		fatal("engine", err)
	}
	if len(cfg.MetadataWatch) > 0 {
		e.meta = meta
	}
	slog.Info("pickle starting", "version", version, "cluster", cfg.Cluster, "branch", cfg.GitBranch, "secretFingerprints", len(cfg.FingerprintKey) > 0, "secretEncryption", cfg.Encrypter != nil)
	if err := e.run(ctx); err != nil {
		fatal("run", err)
	}
	slog.Info("pickle stopped")
}

func restConfig() (*rest.Config, error) {
	if kc := os.Getenv("KUBECONFIG"); kc != "" {
		return clientcmd.BuildConfigFromFlags("", kc)
	}
	return rest.InClusterConfig()
}

func fatal(what string, err error) {
	slog.Error(what, "err", err)
	os.Exit(1)
}
