package provision

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"

	"csfleet/orchestrator/internal/install"
)

const (
	steamAppID = "730"
	cs2Image   = "joedwards32/cs2:latest"
	// upToDateURL is Valve's own server-version check — the same one a running
	// CS2 server polls to decide it's outdated. We gate SteamCMD on it rather
	// than on a third-party PICS mirror (api.steamcmd.net), which has lagged
	// Steam by days and made provisioning skip real updates.
	upToDateURL = "https://api.steampowered.com/ISteamApps/UpToDateCheck/v1/?appid=" + steamAppID + "&version="
	// steamUID is the uid/gid the joedwards32/cs2 image runs as (the
	// unprivileged "steam" user). The SteamCMD and server-instance containers
	// both run as this user, so base/ must be writable by it.
	steamUID = 1000
	// maxSteamAttempts bounds the retry loop for resumable SteamCMD updates that
	// report an incomplete (0x6) state after an interrupted download.
	maxSteamAttempts = 4
)

// ensureBaseOwnership makes base/ writable by the in-container steam user.
//
// The orchestrator runs as root (it mounts overlays and drives nftables), so
// everything it writes into base/ — the MetaMod/CSS tree, core.json, the baked
// scripts — starts root-owned. The steam-user (uid 1000) containers then get
// EACCES: SteamCMD on update, and CSS plugins creating their configs/ and
// logs/ entries (copy-up keeps the root owner, so the overlay doesn't help).
//
// Run calls it before SteamCMD and again after its own writes. Only entries
// not already steam-owned are changed, so the steady state is a read-only
// walk. A non-root orchestrator can't chown and already owns what it wrote.
func ensureBaseOwnership(base string) error {
	if os.Geteuid() != steamUID && os.Geteuid() != 0 {
		return nil
	}
	changed := 0
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == steamUID && st.Gid == steamUID {
			return nil
		}
		changed++
		return os.Lchown(path, steamUID, steamUID)
	})
	if changed > 0 {
		logf("chowned %d entries under %s to steam (uid %d)", changed, base, steamUID)
	}
	return err
}

func ensureGame(ctx context.Context, cli *client.Client, p paths, rec receipt) (gameReceipt, error) {
	installed, present := currentBuildID(p)
	version, haveVersion := installedPatchVersion(p)

	if present && haveVersion {
		upToDate, required, err := steamUpToDate(version)
		switch {
		case err != nil:
			logf("could not check game version with Steam (%v) — running SteamCMD", err)
		case upToDate:
			logf("game up to date (version %s, buildid %s)", version, installed)
			return gameReceipt{BuildID: installed}, nil
		default:
			logf("game outdated: installed version %s, Steam requires %s", version, required)
		}
	}

	logf("updating CS2 (appid %s) at %s via SteamCMD", steamAppID, p.base)

	// SteamCMD frequently reports state 0x6 (update-required|fully-installed)
	// when a large download is interrupted mid-job — common on remote hosts with
	// throttled/latent CDN transfers. The update is resumable, so retry until the
	// manifest reports fully-installed rather than failing after a single pass.
	for attempt := 1; attempt <= maxSteamAttempts; attempt++ {
		if err := steamUpdate(ctx, cli, p); err != nil {
			return rec.Game, err
		}
		if id, ok := currentBuildID(p); ok {
			logf("game at buildid %s", id)
			return gameReceipt{BuildID: id}, nil
		}
		logf("game still incomplete after SteamCMD attempt %d/%d — retrying", attempt, maxSteamAttempts)
	}

	return rec.Game, fmt.Errorf("game still reports incomplete after %d update attempts", maxSteamAttempts)
}

// steamUpToDate asks Steam whether a server at the given PatchVersion may still
// serve clients. required is the version Steam asks for when it may not.
func steamUpToDate(version string) (upToDate bool, required string, err error) {
	var check struct {
		Response struct {
			Success  bool   `json:"success"`
			UpToDate bool   `json:"up_to_date"`
			Message  string `json:"message"`
		} `json:"response"`
	}
	if err := install.FetchJSONLive(upToDateURL+url.QueryEscape(version), &check); err != nil {
		return false, "", err
	}
	if !check.Response.Success {
		return false, "", fmt.Errorf("UpToDateCheck rejected version %q: %s", version, check.Response.Message)
	}
	return check.Response.UpToDate, strings.TrimPrefix(check.Response.Message, "Server version required: "), nil
}

var (
	patchVersionField = regexp.MustCompile(`(?m)^PatchVersion=(\S+)`)
	errNoPatchVersion = errors.New("no PatchVersion in game/csgo/steam.inf")
)

// installedPatchVersion reads the game's PatchVersion (e.g. 1.42.0.1) from
// steam.inf, the version string UpToDateCheck compares against.
func installedPatchVersion(p paths) (string, bool) {
	inf, err := os.ReadFile(p.steamInf)
	if err != nil {
		return "", false
	}
	m := patchVersionField.FindSubmatch(inf)
	if m == nil {
		return "", false
	}
	return string(m[1]), true
}

// seccomp:unconfined: Docker's default seccomp profile blocks an i386 syscall
// the 32-bit Steam client needs, which otherwise makes SteamCMD falsely report
// "needs to be online to update" (same fix as docker-compose.yml).
//
// SteamCMD exits 8 when the app isn't fully installed after the job (state
// 0x6). That's resumable, so the script maps it to success and leaves the
// verdict to ensureGame's currentBuildID check and retry loop.
func steamUpdate(ctx context.Context, cli *client.Client, p paths) error {
	if err := os.MkdirAll(p.base, 0o755); err != nil {
		return err
	}
	// Anonymous logins are denied the manifest request codes for superseded
	// depot manifests, which SteamCMD needs to diff an existing install against
	// the new build: every delta update fails "Access Denied" and leaves the app
	// in state 0x6 without downloading anything. Dropping the appmanifest makes
	// SteamCMD treat base/ as a fresh install into a populated dir — it verifies
	// the files on disk against the current manifests and fetches only what
	// differs. We pass `validate` anyway, so the forced full verify is free.
	if err := os.Remove(p.appManifest); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("drop appmanifest: %w", err)
	}
	script := `
bash "${STEAMCMDDIR}/steamcmd.sh" \
  +force_install_dir "${STEAMAPPDIR}" \
  +@bClientTryRequestManifestWithoutCode 1 \
  +login anonymous \
  +app_update ` + steamAppID + ` validate \
  +quit
rc=$?
[ "$rc" -eq 8 ] && exit 0
exit "$rc"
`
	if err := runEphemeral(ctx, cli, &container.Config{
		Image:      cs2Image,
		User:       fmt.Sprintf("%d:%d", steamUID, steamUID),
		Entrypoint: []string{"bash"},
		Cmd:        []string{"-c", script},
	}, &container.HostConfig{
		SecurityOpt: []string{"seccomp=unconfined"},
		Binds:       []string{p.base + ":/home/steam/cs2-dedicated"},
	}, "csfleet-game-update"); err != nil {
		return fmt.Errorf("steamcmd update: %w", err)
	}
	return nil
}

var (
	stateFullyInstalled = regexp.MustCompile(`"StateFlags"\s*"4"`)
	buildIDField        = regexp.MustCompile(`"buildid"\s*"(\d+)"`)
)

func currentBuildID(p paths) (id string, ok bool) {
	manifest, err := os.ReadFile(p.appManifest)
	if err != nil || !stateFullyInstalled.Match(manifest) {
		return "", false
	}
	m := buildIDField.FindSubmatch(manifest)
	if m == nil {
		return "", false
	}
	return string(m[1]), true
}
