package provision

import (
	"context"
	"log"
	"time"
)

const (
	// watchInterval is how often a running orchestrator asks Steam whether the
	// installed game is still current.
	watchInterval = 10 * time.Minute

	// heldRetry is how long WatchGame waits before re-triggering an update for
	// a version that startup provisioning already failed to reach. Steam can
	// require a new version before SteamCMD can download it; without the hold,
	// every check would restart into another full verify that lands on the
	// same old build.
	heldRetry = time.Hour
)

// WatchGame calls outdated, at most once, when Steam stops accepting the
// installed game version. The caller restarts the orchestrator, which runs
// provisioning (the only place base/ is updated) again on boot.
//
// Call it after Run. If base/ is already outdated then, provisioning just
// tried and failed to reach the required version, so that version is held
// for heldRetry before it may trigger a restart.
func WatchGame(ctx context.Context, root string, outdated func(required string)) {
	p := newPaths(root)

	var held string
	var holdUntil time.Time
	if upToDate, required, err := gameStatus(p); err == nil && !upToDate {
		held, holdUntil = required, time.Now().Add(heldRetry)
		log.Printf("[update] still outdated after provisioning (Steam requires %s); retrying at %s",
			required, holdUntil.Format(time.Kitchen))
	}

	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		upToDate, required, err := gameStatus(p)
		switch {
		case err != nil:
			log.Printf("[update] version check failed: %v", err)
			continue
		case upToDate:
			continue
		case required == held && time.Now().Before(holdUntil):
			continue
		}
		log.Printf("[update] game outdated (Steam requires %s)", required)
		outdated(required)
		return
	}
}

// gameStatus reports whether Steam still accepts the installed game version.
func gameStatus(p paths) (upToDate bool, required string, err error) {
	version, ok := installedPatchVersion(p)
	if !ok {
		return false, "", errNoPatchVersion
	}
	return steamUpToDate(version)
}
