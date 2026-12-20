package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"

	"csfleet/orchestrator/api"
	"csfleet/orchestrator/database"
	"csfleet/orchestrator/fleet"
	"csfleet/orchestrator/internal/install"
	"csfleet/orchestrator/internal/logbuf"
	"csfleet/orchestrator/provision"
	"csfleet/orchestrator/proxy"
)

const (
	mariaImage  = "mariadb:11"  // db img name
	mariaDBName = "cs2-mariadb" // db docker container name

	netName    = "csfleet"       // user-defined bridge every container shares
	netSubnet  = "172.30.0.0/24" // fixed subnet so we can assign static IPs
	netGateway = "172.30.0.1"
	mariaIP    = "172.30.0.2" // maria's static address on the bridge

	// hostIPPrefix is the /24 host prefix the API auto-allocates server IPs from.
	// Reserved low addresses (.1 gateway, .2 maria, .3 nginx) sit below its floor.
	hostIPPrefix = "172.30.0."
)

// ensureNetwork creates the shared bridge with a fixed subnet if it's missing,
// so containers can be given static IPs the proxy can DNAT to. A pre-existing
// network whose subnet no longer matches (e.g. a crash skipped teardown and the
// constants have since changed) is torn down and recreated.
func ensureNetwork(ctx context.Context, cli *client.Client, name, subnet, gateway string) error {
	if existing, err := cli.NetworkInspect(ctx, name, network.InspectOptions{}); err == nil {
		if networkHasSubnet(existing, subnet) {
			return nil
		}
		log.Printf("[orchestrator] network %s has stale subnet, recreating as %s", name, subnet)
		if err := removeNetwork(ctx, cli, name); err != nil {
			return fmt.Errorf("remove stale network %s: %w", name, err)
		}
	}
	_, err := cli.NetworkCreate(ctx, name, network.CreateOptions{
		Driver: "bridge",
		IPAM: &network.IPAM{
			Config: []network.IPAMConfig{{Subnet: subnet, Gateway: gateway}},
		},
	})
	return err
}

// networkHasSubnet reports whether the network already uses the wanted subnet.
func networkHasSubnet(n network.Inspect, subnet string) bool {
	for _, c := range n.IPAM.Config {
		if c.Subnet == subnet {
			return true
		}
	}
	return false
}

// removeNetwork tears down the shared bridge. Any still-attached endpoints are
// force-disconnected first
func removeNetwork(ctx context.Context, cli *client.Client, name string) error {
	existing, err := cli.NetworkInspect(ctx, name, network.InspectOptions{})
	if err != nil {
		return nil // already gone
	}
	for id := range existing.Containers {
		if err := cli.NetworkDisconnect(ctx, name, id, true); err != nil {
			log.Printf("[orchestrator] disconnect %s from %s: %v", id, name, err)
		}
	}
	return cli.NetworkRemove(ctx, name)
}

// killOrphans removes csfleet-* game server containers left from a previous
// crash, similar to how ensureNetwork recreates a stale bridge.
func killOrphans(ctx context.Context, cli *client.Client) {
	containers, err := cli.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("name", "csfleet-")),
	})
	if err != nil {
		log.Printf("[orchestrator] list containers for orphan cleanup: %v", err)
		return
	}
	for _, c := range containers {
		for _, n := range c.Names {
			name := strings.TrimPrefix(n, "/")
			if strings.HasPrefix(name, "csfleet-") {
				log.Printf("[orchestrator] killing orphan container %s (%s)", name, c.ID[:12])
				t := 10
				cli.ContainerStop(ctx, c.ID, container.StopOptions{Timeout: &t})
				cli.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true})
			}
		}
	}
}

// repoRoot is the working directory the binary runs from (the repo root),
// overridable with CSFLEET_ROOT.
func repoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		log.Fatalf("cannot resolve working directory (set CSFLEET_ROOT): %v", err)
	}
	return wd
}

// exitRestart is the exit status when the orchestrator wanted to restart but
// could not re-exec itself (e.g. its binary was removed). Under a supervisor
// such as systemd's Restart=on-failure, that still ends in a restart.
const exitRestart = 75

// logLines is how much of its own log the orchestrator keeps for the web UI.
const logLines = 5000

func main() {
	// First, so everything from provisioning onward reaches the UI's log view.
	logs := logbuf.Install(os.Stderr, logLines)
	if run(logs) {
		reexec()
	}
}

// reexec restarts the orchestrator by itself: it replaces this process with a
// fresh run of the same binary (re-read from disk, so a newly deployed build
// is picked up), and boot-time provisioning runs again. No supervisor is
// needed; the PID stays the same, so systemd doesn't see a restart and
// running ./csfleet by hand works the same. Exiting is the fallback only when
// the exec itself fails.
func reexec() {
	exe, err := os.Executable()
	if err == nil {
		log.Printf("[orchestrator] re-executing %s", exe)
		err = syscall.Exec(exe, os.Args, os.Environ())
	}
	log.Printf("[orchestrator] re-exec failed (%v); exiting for the supervisor to restart", err)
	os.Exit(exitRestart)
}

// run brings the orchestrator up and blocks until a signal, or until the game
// goes outdated: then it returns true once everything is torn down, so main
// can restart into provisioning.
func run(logs *logbuf.Buffer) (restart bool) {
	root := repoRoot()
	loadDotenv(filepath.Join(root, ".env"))
	install.ConfigureCache(root)
	cfg := configFromEnv()
	ctx := context.Background()

	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		log.Fatalf("[orchestrator] docker client: %v", err)
	}
	defer cli.Close()

	// NewClientWithOpts doesn't touch the daemon; ping so a missing/stopped
	// Docker fails fast with an actionable message instead of deep in provisioning.
	if _, err := cli.Ping(ctx); err != nil {
		log.Fatalf("[orchestrator] cannot reach the Docker daemon (%v)\n"+
			"  Docker must be installed and running. On most distros:\n"+
			"    install: https://docs.docker.com/engine/install/\n"+
			"    start:   sudo systemctl enable --now docker", err)
	}

	killOrphans(ctx, cli)

	if err := ensureNetwork(ctx, cli, netName, netSubnet, netGateway); err != nil {
		log.Fatalf("[orchestrator] network: %v", err)
	}
	// Registered here so LIFO runs it after every container-removing defer below
	// (store.Close, inst.Stop) but before cli.Close — the bridge is empty by then.
	defer func() {
		if err := removeNetwork(ctx, cli, netName); err != nil {
			log.Printf("[orchestrator] remove network %s: %v", netName, err)
		}
	}()

	store, err := database.Start(ctx, cli, database.Config{
		Image:     mariaImage,
		Container: mariaDBName,
		Network:   netName,
		IP:        mariaIP,
		Host:      cfg.DBHost,
		Name:      cfg.DBName,
		User:      cfg.DBUser,
		Pass:      cfg.DBPass,
		RootPass:  cfg.DBRootPass,
		Port:      cfg.DBPort,
		DataDir:   filepath.Join(root, "mariadb-data"),
	})
	if err != nil {
		log.Fatalf("[orchestrator] database: %v", err)
	}
	defer store.Close(context.Background())

	if err := provision.Run(ctx, root, cli); err != nil {
		log.Fatalf("[orchestrator] provision: %v", err)
	}

	px := proxy.New(proxy.Config{Table: netName, Subnet: netSubnet})
	if err := px.Start(ctx); err != nil {
		log.Fatalf("[orchestrator] proxy: %v", err)
	}
	defer px.Stop()

	mgr := fleet.New(store, px, cli, root)

	// Serve the built SPA from the same listener as the API.
	staticDir := filepath.Join(root, "frontend", "build")
	if _, err := os.Stat(staticDir); err != nil {
		log.Printf("[orchestrator] SPA build not found at %s — serving API only (run `npm run build` in frontend/)", staticDir)
		staticDir = ""
	}
	// Seed admin lives only in memory; only its bcrypt hash reaches the API.
	adminHash, err := api.HashPassword(cfg.AdminPass)
	if err != nil {
		log.Fatalf("[orchestrator] hash admin password: %v", err)
	}
	apiSrv := api.New(api.Config{
		Addr:          cfg.APIAddr,
		IPPrefix:      hostIPPrefix,
		StaticDir:     staticDir,
		AdminUser:     cfg.AdminUser,
		AdminPassHash: adminHash,
		JWTSecret:     cfg.JWTSecret,
		TLSDomains:    cfg.TLSDomains,
		TLSEmail:      cfg.TLSEmail,
		HTTPAddr:      cfg.HTTPAddr,
	}, store, mgr, logs)

	// runCtx cancels on the first SIGINT/SIGTERM; the long-running services derive
	// from it, while setup and the teardown defers above keep using the background
	// ctx so cleanup still runs after a signal.
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// cancelRun ends the run for an update restart while signals stay caught,
	// so a SIGTERM during that teardown can't kill it halfway.
	runCtx, cancelRun := context.WithCancel(sigCtx)
	defer cancelRun()

	mgrDone := make(chan struct{})
	go func() {
		defer close(mgrDone)
		if err := mgr.Run(runCtx); err != nil {
			log.Printf("[orchestrator] manager: %v", err)
		}
	}()
	go func() {
		if err := apiSrv.Run(runCtx); err != nil {
			log.Printf("[orchestrator] api: %v", err)
		}
	}()

	outdated := make(chan string, 1)
	go provision.WatchGame(runCtx, root, func(required string) { outdated <- required })

	log.Println("[orchestrator] ready — waiting for signal")
	select {
	case <-runCtx.Done():
		log.Println("[orchestrator] shutting down")
	case required := <-outdated:
		log.Printf("[orchestrator] restarting to update CS2 to %s", required)
		restart = true
		cancelRun()
	}
	mgr.Stop()
	<-mgrDone // let workers tear down their containers before the defers remove the network
	return restart
}
