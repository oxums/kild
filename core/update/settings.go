package update

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// trusted is how a setting the root updater acts on is read. The service user
// can write instance.yaml and the database, so the download source and the
// signature policy come only from the environment (the systemd units, or under
// another init system the launchers and /etc/<name>/<name>.env, all of which
// root owns; install.sh --base-url writes KILD_UPDATE_BASE_URL there) and the
// defaults. Otherwise a compromised server could point root at its own binary.
const trusted = " Read from the environment only (the systemd units, or /etc/<name>/<name>.env under OpenRC, runit and SysVinit; install.sh writes it), never from instance.yaml or the dashboard, because root acts on it."

var (
	SetChannel = config.NewEnum("update.channel", "stable", []string{"stable", "beta", "nightly"},
		config.Desc("Release channel", "Which releases this instance is offered. stable: tested releases. beta: release candidates and stable releases, whichever is newer. nightly: every build. Switching to a more stable channel never downgrades: you stay on your version until that channel passes it."),
		config.GroupOf("update"))
	SetCheckEnabled = config.NewBool("update.check.enabled", true,
		config.Desc("Check for updates", "Look for a newer release in the background and show a notice. Whether it is also installed by itself is update.auto."),
		config.GroupOf("update"))
	SetStableDelay = config.NewDuration("update.stable_delay", 48*time.Hour,
		config.Desc("Wait before offering a stable release", "On the stable channel, a release is offered (and installed automatically, see update.auto) only once it has been out this long, so early problems are found and fixed first. If two come out close together, each waits its own time: the older one is offered first. The beta and nightly channels get every release at once. 0: no wait."),
		config.Range(0, float64((30*24*time.Hour).Milliseconds())), config.UnitOf("ms"), config.GroupOf("update"))
	SetAuto = config.NewEnum("update.auto", "patch", []string{"off", "patch", "minor", "all"},
		config.Desc("Install updates automatically", "Which newer releases the background check installs by itself, with the same health check and automatic rollback as the Update button. off: only notify. patch: x.y.Z fixes only. minor: also x.Y.0 releases. all: also new major versions. A release that failed and was rolled back is not retried."),
		config.GroupOf("update"))
	SetCheckInterval = config.NewDuration("update.check.interval", 24*time.Hour,
		config.Desc("Check interval", "How often to look for a newer release."),
		config.Range(float64(time.Hour.Milliseconds()), float64((30*24*time.Hour).Milliseconds())), config.UnitOf("ms"), config.GroupOf("update"))
	SetCheckDelay = config.NewDuration("update.check.initial_delay", time.Minute,
		config.Desc("First check after start", "Wait this long after the server starts before the first check, so a restart loop does not hammer the release server."),
		config.Range(0, float64(time.Hour.Milliseconds())), config.UnitOf("ms"), config.GroupOf("update"), config.IsAdvanced())
	SetHTTPTimeout = config.NewDuration("update.http.timeout", 30*time.Second,
		config.Desc("Request timeout", "Timeout for update checks and the small release files (checksums, signatures). The binary download uses helpers.timeout.*."),
		config.Range(1000, float64((10*time.Minute).Milliseconds())), config.UnitOf("ms"), config.GroupOf("update"), config.IsAdvanced())

	SetBaseURL = config.NewString("update.base_url", "",
		config.Desc("Release base URL", "Where releases are downloaded from: <base>/v<version>/kild_<version>_linux_<arch>.tar.gz with SHA256SUMS next to it, and <base>/<channel>.txt naming each channel's version. Empty: the download site this build was published to (GitHub releases for builds without one). Point it at a mirror or an R2/S3 bucket."+trusted),
		config.GroupOf("update"), config.IsAdvanced())
	SetGitHubRepo = config.NewString("update.github.repo", "oxums/kild",
		config.Desc("GitHub repository", "owner/name of the repository whose releases are used when update.base_url is empty."+trusted),
		config.GroupOf("update"), config.IsAdvanced())
	SetGitHubAPI = config.NewString("update.github.api", "https://api.github.com",
		config.Desc("GitHub API", "GitHub API root (GitHub Enterprise: https://<host>/api/v3)."+trusted),
		config.GroupOf("update"), config.IsAdvanced())
	SetSignature = config.NewEnum("update.signature", "auto", []string{"auto", "require", "off"},
		config.Desc("Signature check", "auto: verify the cosign signature of SHA256SUMS when cosign is installed and the release is signed, warn otherwise. require: refuse unsigned releases or a missing cosign. off: checksums only."+trusted),
		config.GroupOf("update"), config.IsAdvanced(), config.IsDangerous())
	SetCosign = config.NewString("update.cosign.path", "cosign",
		config.Desc("cosign program", "Path or name of the cosign binary used to verify signatures."+trusted),
		config.GroupOf("update"), config.IsAdvanced())
	SetCosignKey = config.NewString("update.cosign.key", "",
		config.Desc("cosign public key", "Path to a cosign public key for releases signed with a key (a self-hosted mirror). Empty: keyless, checked against the identity and issuer below."+trusted),
		config.GroupOf("update"), config.IsAdvanced())
	SetCosignIdentity = config.NewString("update.cosign.identity", `^https://github.com/oxums/kild/\.github/workflows/release\.ya?ml@refs/tags/v.*$`,
		config.Desc("Signer identity", "Regular expression the keyless signing certificate's identity must match."+trusted),
		config.GroupOf("update"), config.IsAdvanced())
	SetCosignIssuer = config.NewString("update.cosign.issuer", "https://token.actions.githubusercontent.com",
		config.Desc("Signer OIDC issuer", "OIDC issuer of the keyless signing certificate."+trusted),
		config.GroupOf("update"), config.IsAdvanced())

	SetHealthTimeout = config.NewDuration("update.health.timeout", 60*time.Second,
		config.Desc("Health check timeout", "How long the new server has to answer /v1/health before the update is rolled back."),
		config.Range(1000, float64((30*time.Minute).Milliseconds())), config.UnitOf("ms"), config.GroupOf("update"))
	SetAgentSettle = config.NewDuration("update.agent.settle", 5*time.Second,
		config.Desc("Agent settle time", "After the agent restarts on the new version it must stay up this long without restarting, or the update is rolled back."),
		config.Range(1000, float64((10*time.Minute).Milliseconds())), config.UnitOf("ms"), config.GroupOf("update"), config.IsAdvanced())
	SetRestoreDB = config.NewBool("update.rollback.restore_database", true,
		config.Desc("Restore the database on rollback", "When an update is rolled back before the new server ever became healthy, put back the database copy taken just before it. Migrations are additive, so the previous version also reads the new schema; this only undoes a migration that went wrong."),
		config.GroupOf("update"), config.IsAdvanced())
	SetKeepBackups = config.NewInt("update.backups.keep", 5,
		config.Desc("Database copies to keep", "Pre-update database copies kept in <data>/backups; older ones the updater made are deleted after a successful update."),
		config.Range(1, 100), config.GroupOf("update"))
	SetDiskHeadroom = config.NewInt("update.disk.headroom", 256<<20,
		config.Desc("Free disk to keep", "An update refuses to start unless the disks hold the download, the binary copies and the database copy plus this much."),
		config.UnitOf("bytes"), config.Range(0, 1<<40), config.GroupOf("update"), config.IsAdvanced())
	SetWatchInterval = config.NewDuration("update.watch.interval", 2*time.Second,
		config.Desc("Request watch interval", "Under OpenRC, runit and SysVinit a small root service looks for the dashboard's update request this often and applies it; systemd starts the updater from a path unit instead and ignores this."+trusted),
		config.Range(200, float64(time.Minute.Milliseconds())), config.UnitOf("ms"), config.GroupOf("update"), config.IsAdvanced())
	SetWorkDir = config.NewString("update.work_dir", "",
		config.Desc("Updater work directory", "Root-owned directory for downloads and the updater's state. Empty: next to the data directory (<data>-update, e.g. /var/lib/kild-update)."+trusted),
		config.GroupOf("update"), config.IsAdvanced())
)
