package config

import (
	"path/filepath"
	"sync"

	"github.com/spf13/cast"
	"github.com/spf13/viper"
)

var LogsFolder = asString("logs", "logs")

// LogRetentionDays is how many days of rotated panel logs are kept; 0 keeps them forever
var LogRetentionDays = asInt("logRetentionDays", 14)
var WebHost = asString("web.host", "0.0.0.0:8080")

// Templates source (custom VPS JSON index)
var TemplatesURL = asString("templates.url", "")

var PanelEnabled = asBool("panel.enable", true)

// ServersAutoInstall runs the template's installation as soon as a server is created, so it
// is ready to start without anyone pressing Install
var ServersAutoInstall = asBool("panel.servers.autoInstall", true)

// BackupsMaxPerServer caps the backups a server's users keep (administrators are not capped;
// 0 turns it off). Backups do not count against the server's disk, so without a cap one
// customer could fill the node's backup disk.
var BackupsMaxPerServer = asInt("panel.backups.maxPerServer", 10)

// StatsEnabled sends the anonymous daily usage count (a one-way id, the version and the number
// of servers) behind the active-panel figure on aetherpanel.es; see internal/stats
var StatsEnabled = asBool("panel.stats.enabled", true)

var DatabaseDialect = asString("panel.database.dialect", "sqlite3")
var DatabaseURL = asString("panel.database.url", "")
var DatabaseLoggingEnabled = asBool("panel.database.log", false)

var WebRoot = asString("panel.web.files", "www")

var PanelWebCookiesSecure = asBool("panel.web.cookies.secure", false)
var PanelWebCookiesHTTPOnly = asBool("panel.web.cookies.httpOnly", true)
var PanelWebCookiesDomain = asString("panel.web.cookies.domain", "")
var PanelWebCookiesAge = asInt("panel.web.cookies.age", 86400*30)
var PanelWebCookiesSameSite = asString("panel.web.cookies.sameSite", "Strict")
var PanelWebCookiesPath = asString("panel.web.cookies.path", "/")

var EmailTemplateFolder = asString("panel.email.templateFolder", "")
var EmailProvider = asString("panel.email.provider", "")
var EmailFrom = asString("panel.email.from", "")
var EmailDomain = asString("panel.email.domain", "")
var EmailHost = asString("panel.email.host", "")
var EmailKey = asString("panel.email.key", "")
var EmailUsername = asString("panel.email.username", "")
var EmailPassword = asString("panel.email.password", "")
var CompanyName = asString("panel.settings.companyName", "SkyPanel")
var DefaultTheme = asString("panel.settings.defaultTheme", "SkyPanel")
var ThemeSettings = asString("panel.settings.themeSettings", "{}")
var MasterURL = asString("panel.settings.masterUrl", "http://localhost:8080")
var NodeIP = asString("panel.settings.nodeIp", "0.0.0.0")
var GeminiAPIKey = asString("panel.settings.geminiApiKey", "")
var HideAIAnalysis = asBool("panel.settings.hideAiAnalysis", false)

// AIFileTools lets the server assistant read and change the files of the server it is opened
// on, within the user's file permissions; it asks before it changes or deletes anything. Off,
// the assistant only answers questions, as it did before it had tools.
var AIFileTools = asBool("panel.settings.aiFileTools", true)

// NotificationLanguage is the language ("es" or "en") of what the panel sends outside its own
// pages: Discord, Telegram and webhook alerts, the panel's Discord reports and extension
// events. Spanish by default, which is what installs sent before it existed. Remote nodes get
// the panel's value with every status poll; one set in a node's own config or environment
// wins there.
var NotificationLanguage = asString("panel.settings.notificationLanguage", "es")

// Experimental features are off until an admin turns them on in the panel settings
var ExperimentalVersionSwitch = asBool("panel.experimental.versionSwitch", false)
var ExperimentalPropertiesEditor = asBool("panel.experimental.propertiesEditor", false)
var ExperimentalServerClone = asBool("panel.experimental.serverClone", false)

var DiscordWebhook = asString("panel.notifications.discordWebhook", "")
var DiscordWebhookSystem = asString("panel.notifications.discordWebhookSystem", "")
var DiscordWebhookNode = asString("panel.notifications.discordWebhookNode", "")
var DiscordWebhookExTransfer = asString("panel.notifications.discordWebhookExTransfer", "")
var LicenseKey = asString("panel.license.key", "")
var LicenseStatus = asString("panel.license.status", "free")
var LicenseServerID = asString("panel.license.serverId", "")
var LicenseServerIP = asString("panel.license.serverIp", "")
var SessionKey = asString("panel.sessionKey", "")
var RegistrationEnabled = asBool("panel.registrationEnabled", true)

// RegistrationApproval keeps every account made through public registration unable to sign in
// until an administrator approves it in Users
var RegistrationApproval = asBool("panel.registrationApproval", true)
var PrivateKey = asString("panel.token", "")

// ExTransferKey is the seed of the key this panel signs federated transfer requests with. It
// is kept so a restart in the middle of a transfer does not invalidate the session.
var ExTransferKey = asString("panel.exTransferKey", "")
var TurnstileSiteKey = asString("panel.turnstile.siteKey", "")
var TurnstileSecretKey = asString("panel.turnstile.secretKey", "")
var TurnstileEnabled = asBool("panel.turnstile.enabled", false)

// CaptchaBuiltin is the panel's own anti-bot check on sign-in, sign-up and password resets:
// the browser solves a small proof of work, with no outside service or keys. Turnstile,
// once configured, is used instead.
var CaptchaBuiltin = asBool("panel.captcha.builtin", true)

var DaemonEnabled = asBool("daemon.enable", true)
var ConsoleBuffer = asInt("daemon.console.buffer", 50)
var ConsoleForward = asBool("daemon.console.forward", false)
var SftpHost = asString("daemon.sftp.host", "0.0.0.0:5657")
var SftpKey = asDataFolder("daemon.sftp.key", "sftp.key")
var SftpDebugLog = asBool("daemon.sftp.log", false)
var AuthURL = asString("daemon.auth.url", "http://localhost:8080")
var ClientID = asString("daemon.auth.clientId", "")
var ClientSecret = asString("daemon.auth.clientSecret", "")
var CacheFolder = asDataFolder("daemon.data.cache", "cache")
var ServersFolder = asDataFolder("daemon.data.servers", "servers")
var BackupsFolder = asDataFolder("daemon.data.backups.folder", "backups")
var BinariesFolder = asDataFolder("daemon.data.binaries", "binaries")
var CrashLimit = asInt("daemon.data.crashLimit", 3)

// ExtensionsFolder holds the files of the installed panel extensions, one folder each
var ExtensionsFolder = asDataFolder("panel.extensions.folder", "extensions")

// Off-site backups: every finished backup is also copied to an S3-compatible bucket
var BackupsS3Enabled = asBool("daemon.backups.s3.enabled", false)
var BackupsS3Endpoint = asString("daemon.backups.s3.endpoint", "")
var BackupsS3Region = asString("daemon.backups.s3.region", "")
var BackupsS3Bucket = asString("daemon.backups.s3.bucket", "")
var BackupsS3AccessKey = asString("daemon.backups.s3.accessKey", "")
var BackupsS3SecretKey = asString("daemon.backups.s3.secretKey", "")
var BackupsS3Prefix = asString("daemon.backups.s3.prefix", "aether-backups")

// BackupsS3Insecure talks plain http to the endpoint, for a MinIO on the local network
var BackupsS3Insecure = asBool("daemon.backups.s3.insecure", false)

// BackupsS3PeriodicHours is how often every server gets a copy in the bucket of its own,
// apart from its tasks (0 = never); BackupsS3PeriodicKeep is how many of those copies stay
// there. A server can set its own values in its <id>.offsite file.
var BackupsS3PeriodicHours = asInt("daemon.backups.s3.periodicHours", 0)
var BackupsS3PeriodicKeep = asInt("daemon.backups.s3.periodicKeep", 4)

// Automatic subdomains: servers get <name>.<base domain> through Cloudflare DNS. The token
// only needs Zone → DNS → Edit on that zone. DNSTarget is where records point when a node is
// registered by hostname or a private address; empty uses each node's public address.
var CloudflareAPIToken = asString("panel.dns.cloudflare.token", "")
var CloudflareZoneID = asString("panel.dns.cloudflare.zoneId", "")
var DNSBaseDomain = asString("panel.dns.baseDomain", "")
var DNSTarget = asString("panel.dns.target", "")
var DNSAutoAssign = asBool("panel.dns.autoAssign", false)

// GitHubClientID is the Client ID of a GitHub OAuth App with Device Flow on: users connect
// their account with a code and install repositories into their servers. No secret is needed.
var GitHubClientID = asString("panel.github.clientId", "")

var CurseForgeKey = asString("daemon.curseforge.key", curseforgeKey)
var DataRootFolder = asString("daemon.data.root", "")

// DaemonHostProc is where the host's /proc is mounted when the daemon runs in a container
// (docker-compose mounts it at /host/proc): the node's network traffic is read from the
// host's first process there. Empty reads this process's own /proc.
var DaemonHostProc = asString("daemon.hostProc", "")
var DepotDownloaderVersion = asString("daemon.depotDownloader.version", "latest")
var DepotDownloaderDisableLancache = asBool("daemon.depotDownloader.disableLancache", false)

var TokenPublicURL = asString("token.public", "")

var SecurityForceOpenat = asBool("security.forceOpenat", false)
var SecurityTrustedProxies = asStringArray("security.trustedProxies", []string{})
var SecurityTrustedProxyHeader = asString("security.trustedProxyHeader", "")
var SecurityDisableUnshare = asBool("security.disableUnshare", false)

// SecurityBlockPrivateDownloads also refuses template downloads from private network
// addresses; loopback and link-local addresses are always refused. On by default: some
// templates take the URL from a variable the server's owner edits, and private addresses are
// the Docker networks (the database, the host's own services) and the node's LAN. An install
// that keeps mirrors on its LAN turns it off.
var SecurityBlockPrivateDownloads = asBool("security.blockPrivateDownloads", true)

// DockerEnabled opts out of Docker without converting configured Docker servers to host processes.
var DockerEnabled = asBool("docker.enabled", true)

var DockerRootPath = asString("docker.root", "")
var DockerDisallowHost = asBool("docker.disallowHost", false)

// DockerServersNetwork is the Docker network for game server containers whose template does
// not pick one. Empty keeps them on the panel's own network.
var DockerServersNetwork = asString("docker.serversNetwork", "")

// DockerServerUser is the uid:gid game servers run as when the panel runs as root (installs
// stay root). "0:0" keeps them running as root.
var DockerServerUser = asString("docker.serverUser", "988:988")

// DockerPidsLimit caps the processes and threads of each server container, so a fork bomb in
// a plugin cannot take the whole machine down. 0 removes the cap.
var DockerPidsLimit = asInt("docker.pidsLimit", 4096)

// DockerPrefetchImages are downloaded, and kept up to date, in the background on every Docker
// node, so the first server using one does not wait for it and templates get its latest version.
// Empty turns it off.
var DockerPrefetchImages = asStringArray("docker.prefetchImages", []string{
	"ghcr.io/aether-panel/steamcmd:latest",
	"ghcr.io/aether-panel/ubuntu:latest",
	"ghcr.io/aether-panel/generic:latest",
})

// MinFreeDiskMB is the free space (MB) the node's server folder must keep: an install that
// starts with less is refused, before a game download fills the disk and takes every server
// down. 0 turns the check off.
var MinFreeDiskMB = asInt("daemon.minFreeDiskMB", 2048)

type entry[T ValueType] struct {
	key string
}

type StringEntry struct {
	entry[string]
}
type BoolEntry struct {
	entry[bool]
}
type IntEntry struct {
	entry[int]
}
type StringArrayEntry struct {
	entry[[]string]
}
type DataFolder struct {
	StringEntry
}

type ValueType interface {
	int | int64 | bool | string | []string
}

func (se StringEntry) Value() string {
	return cast.ToString(se.get())
}

func (se DataFolder) Value() string {
	p := cast.ToString(se.get())
	if filepath.IsAbs(p) {
		return p
	}

	return filepath.Join(DataRootFolder.Value(), p)
}

func (se BoolEntry) Value() bool {
	return cast.ToBool(se.get())
}
func (se IntEntry) Value() int {
	return cast.ToInt(se.get())
}
func (se StringArrayEntry) Value() []string {
	return cast.ToStringSlice(se.get())
}

func (se entry[T]) Key() string {
	return se.key
}

func (se entry[T]) Set(value T, save bool) error {
	viperLock.Lock()
	defer viperLock.Unlock()
	viper.Set(se.Key(), value)

	if save {
		return viper.WriteConfig()
	}
	return nil
}

func asDataFolder(key, def string) DataFolder {
	return DataFolder{StringEntry{entry: as[string](key, def)}}
}
func asString(key, def string) StringEntry {
	return StringEntry{entry: as[string](key, def)}
}
func asBool(key string, def bool) BoolEntry {
	return BoolEntry{entry: as[bool](key, def)}
}
func asInt(key string, def int) IntEntry {
	return IntEntry{entry: as[int](key, def)}
}
func asStringArray(key string, def []string) StringArrayEntry {
	return StringArrayEntry{entry: as[[]string](key, def)}
}

func as[T ValueType](key string, def T) entry[T] {
	// We are not using viper for this, because it writes a giant config with the defaults,
	// and we cannot do that to allow for changes in the future

	// viper.SetDefault(key, def)
	defaults[key] = def
	return entry[T]{key: key}
}

// IsSet reports whether the value comes from the config file or the environment
// rather than from the built-in default
func (se entry[T]) IsSet() bool {
	viperLock.RLock()
	defer viperLock.RUnlock()
	return viper.Get(se.Key()) != nil
}

func (se entry[T]) get() interface{} {
	viperLock.RLock()
	val := viper.Get(se.Key())
	viperLock.RUnlock()
	if val == nil {
		val = defaults[se.Key()]
	}

	return val
}

var defaults = make(map[string]interface{})

// viperLock serialises access to viper, which is not safe for concurrent use: settings
// are changed from the API while other goroutines keep reading them
var viperLock sync.RWMutex
