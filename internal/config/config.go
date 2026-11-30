package config

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	PublisherViewers    map[string]string
	AuthMode            string
	ListenAddr          string
	PublicURL           *url.URL
	ContentURL          *url.URL
	DatabaseURL         string
	StorageBackend      string
	StorageRoot         string
	S3Bucket            string
	S3Prefix            string
	S3Region            string
	S3Endpoint          string
	S3UsePathStyle      bool
	CookieSecret        []byte
	OIDCIssuer          string
	OIDCClientID        string
	OIDCClientSecret    string
	OIDCRedirectURL     string
	CFAccessTeamDomain  string
	CFAccessAudience    string
	AdminSubjects       map[string]struct{}
	AdminGroups         map[string]struct{}
	OAuthAudience       string
	OAuthAudiences      []string
	OAuthScope          string
	MaxBundleBytes      int64
	MaxFiles            int
	UploadTTL           time.Duration
	ViewerTicketTTL     time.Duration
	SessionTTL          time.Duration
	MaintenanceInterval time.Duration
	AuditRetention      time.Duration
	TrustProxyCIDRs     []netip.Prefix

	SwitchboardOAuthSubject string
	// AgentSubjects are identities whose live doc writes count as an agent's:
	// the gateway's own service client and any configured agent clients.
	AgentSubjects             map[string]struct{}
	SwitchboardAccessClientID string
	// SwitchboardServiceSubjects are non-person subjects Switchboard may name;
	// each acts as its own never-admin service user.
	SwitchboardServiceSubjects map[string]struct{}
}

const (
	AuthModeOIDC             = "oidc"
	AuthModeCloudflareAccess = "cloudflare_access"
	StorageBackendFilesystem = "filesystem"
	StorageBackendS3         = "s3"
)

func Load() (Config, error) {
	publicURL, err := requiredURL("RENDERCASE_PUBLIC_URL")
	if err != nil {
		return Config{}, err
	}
	contentURL, err := requiredURL("RENDERCASE_CONTENT_URL")
	if err != nil {
		return Config{}, err
	}
	if publicURL.Scheme != "https" && !isLoopbackURL(publicURL) {
		return Config{}, errors.New("RENDERCASE_PUBLIC_URL must use https outside localhost")
	}
	if contentURL.Scheme != "https" && !isLoopbackURL(contentURL) {
		return Config{}, errors.New("RENDERCASE_CONTENT_URL must use https outside localhost")
	}
	if strings.EqualFold(publicURL.Hostname(), contentURL.Hostname()) {
		return Config{}, errors.New("content and management URLs must use separate hostnames")
	}

	secretText := strings.TrimSpace(os.Getenv("RENDERCASE_COOKIE_SECRET"))
	secret, err := base64.StdEncoding.DecodeString(secretText)
	if err != nil || len(secret) < 32 {
		return Config{}, errors.New("RENDERCASE_COOKIE_SECRET must be base64 for at least 32 bytes")
	}

	trustedProxies, err := prefixes(os.Getenv("RENDERCASE_TRUSTED_PROXIES"))
	if err != nil {
		return Config{}, fmt.Errorf("RENDERCASE_TRUSTED_PROXIES: %w", err)
	}
	s3UsePathStyle, err := envBool("RENDERCASE_S3_USE_PATH_STYLE", false)
	if err != nil {
		return Config{}, err
	}
	maxBundleBytes, err := envInt64("RENDERCASE_MAX_BUNDLE_BYTES", 25<<20)
	if err != nil {
		return Config{}, err
	}
	maxFiles, err := envInt("RENDERCASE_MAX_FILES", 500)
	if err != nil {
		return Config{}, err
	}
	uploadTTL, err := envDuration("RENDERCASE_UPLOAD_TTL", 15*time.Minute)
	if err != nil {
		return Config{}, err
	}
	viewerTicketTTL, err := envDuration("RENDERCASE_VIEWER_TICKET_TTL", 5*time.Minute)
	if err != nil {
		return Config{}, err
	}
	sessionTTL, err := envDuration("RENDERCASE_SESSION_TTL", 12*time.Hour)
	if err != nil {
		return Config{}, err
	}
	maintenanceInterval, err := envDuration("RENDERCASE_MAINTENANCE_INTERVAL", time.Hour)
	if err != nil {
		return Config{}, err
	}
	auditRetention, err := envDuration("RENDERCASE_AUDIT_RETENTION", 365*24*time.Hour)
	if err != nil {
		return Config{}, err
	}
	publisherViewers, err := parsePublisherViewers(os.Getenv("RENDERCASE_PUBLISHER_VIEWERS"))
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		PublisherViewers:    publisherViewers,
		AuthMode:            envDefault("RENDERCASE_AUTH_MODE", AuthModeOIDC),
		ListenAddr:          envDefault("RENDERCASE_LISTEN", "127.0.0.1:18100"),
		PublicURL:           publicURL,
		ContentURL:          contentURL,
		DatabaseURL:         strings.TrimSpace(os.Getenv("RENDERCASE_DATABASE_URL")),
		StorageBackend:      envDefault("RENDERCASE_STORAGE_BACKEND", StorageBackendFilesystem),
		StorageRoot:         envDefault("RENDERCASE_STORAGE_ROOT", "/var/lib/rendercase/artifacts"),
		S3Bucket:            strings.TrimSpace(os.Getenv("RENDERCASE_S3_BUCKET")),
		S3Prefix:            strings.Trim(strings.TrimSpace(os.Getenv("RENDERCASE_S3_PREFIX")), "/"),
		S3Region:            envDefault("RENDERCASE_S3_REGION", "us-east-1"),
		S3Endpoint:          strings.TrimRight(strings.TrimSpace(os.Getenv("RENDERCASE_S3_ENDPOINT")), "/"),
		S3UsePathStyle:      s3UsePathStyle,
		CookieSecret:        secret,
		OIDCIssuer:          strings.TrimRight(strings.TrimSpace(os.Getenv("RENDERCASE_OIDC_ISSUER")), "/"),
		OIDCClientID:        strings.TrimSpace(os.Getenv("RENDERCASE_OIDC_CLIENT_ID")),
		OIDCClientSecret:    strings.TrimSpace(os.Getenv("RENDERCASE_OIDC_CLIENT_SECRET")),
		OIDCRedirectURL:     strings.TrimSpace(os.Getenv("RENDERCASE_OIDC_REDIRECT_URL")),
		CFAccessTeamDomain:  strings.TrimRight(strings.TrimSpace(os.Getenv("RENDERCASE_CF_ACCESS_TEAM_DOMAIN")), "/"),
		CFAccessAudience:    strings.TrimSpace(os.Getenv("RENDERCASE_CF_ACCESS_AUD")),
		AdminSubjects:       csvSet(os.Getenv("RENDERCASE_ADMIN_SUBJECTS")),
		AdminGroups:         csvSet(os.Getenv("RENDERCASE_ADMIN_GROUPS")),
		OAuthAudience:       envDefault("RENDERCASE_OAUTH_AUDIENCE", publicURL.String()+"mcp"),
		OAuthScope:          envDefault("RENDERCASE_OAUTH_SCOPE", "rendercase:mcp"),
		MaxBundleBytes:      maxBundleBytes,
		MaxFiles:            maxFiles,
		UploadTTL:           uploadTTL,
		ViewerTicketTTL:     viewerTicketTTL,
		SessionTTL:          sessionTTL,
		MaintenanceInterval: maintenanceInterval,
		AuditRetention:      auditRetention,
		TrustProxyCIDRs:     trustedProxies,

		SwitchboardOAuthSubject:   strings.TrimSpace(os.Getenv("RENDERCASE_SWITCHBOARD_OAUTH_SUBJECT")),
		AgentSubjects:             agentSubjects(os.Getenv("RENDERCASE_AGENT_SUBJECTS"), os.Getenv("RENDERCASE_SWITCHBOARD_OAUTH_SUBJECT")),
		SwitchboardAccessClientID: strings.TrimSpace(os.Getenv("RENDERCASE_SWITCHBOARD_ACCESS_CLIENT_ID")),

		SwitchboardServiceSubjects: csvSet(os.Getenv("RENDERCASE_SWITCHBOARD_SERVICE_SUBJECTS")),
	}
	cfg.OAuthAudiences = csv(os.Getenv("RENDERCASE_OAUTH_AUDIENCES"))
	if len(cfg.OAuthAudiences) == 0 {
		cfg.OAuthAudiences = []string{cfg.OAuthAudience}
	} else if !contains(cfg.OAuthAudiences, cfg.OAuthAudience) {
		cfg.OAuthAudiences = append([]string{cfg.OAuthAudience}, cfg.OAuthAudiences...)
	}
	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("RENDERCASE_DATABASE_URL is required")
	}
	switch cfg.StorageBackend {
	case StorageBackendFilesystem:
	case StorageBackendS3:
		if cfg.S3Bucket == "" || cfg.S3Region == "" {
			return Config{}, errors.New("RENDERCASE_S3_BUCKET and RENDERCASE_S3_REGION are required in s3 storage mode")
		}
		if cfg.S3Endpoint != "" {
			endpoint, endpointErr := url.Parse(cfg.S3Endpoint)
			if endpointErr != nil || (endpoint.Scheme != "https" && !isLoopbackURL(endpoint)) || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
				return Config{}, errors.New("RENDERCASE_S3_ENDPOINT must be an HTTPS origin outside localhost")
			}
		}
	default:
		return Config{}, fmt.Errorf("RENDERCASE_STORAGE_BACKEND must be %q or %q", StorageBackendFilesystem, StorageBackendS3)
	}
	if cfg.OIDCIssuer == "" {
		return Config{}, errors.New("RENDERCASE_OIDC_ISSUER is required for MCP bearer authentication")
	}
	switch cfg.AuthMode {
	case AuthModeOIDC:
		if cfg.OIDCClientID == "" || cfg.OIDCRedirectURL == "" {
			return Config{}, errors.New("OIDC client ID and redirect URL are required in oidc auth mode")
		}
	case AuthModeCloudflareAccess:
		if err := validateCFAccess(cfg.CFAccessTeamDomain, cfg.CFAccessAudience); err != nil {
			return Config{}, err
		}
	default:
		return Config{}, fmt.Errorf("RENDERCASE_AUTH_MODE must be %q or %q", AuthModeOIDC, AuthModeCloudflareAccess)
	}
	if err := validateServiceSubjects(cfg); err != nil {
		return Config{}, err
	}
	if cfg.MaxBundleBytes <= 0 || cfg.MaxFiles <= 0 || cfg.MaintenanceInterval <= 0 || cfg.AuditRetention <= 0 {
		return Config{}, errors.New("bundle and maintenance limits must be positive")
	}
	return cfg, nil
}

var validServiceSubject = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,254}$`)

func validateServiceSubjects(cfg Config) error {
	if len(cfg.SwitchboardServiceSubjects) == 0 {
		return nil
	}
	if cfg.AuthMode != AuthModeCloudflareAccess || cfg.SwitchboardAccessClientID == "" {
		return errors.New("RENDERCASE_SWITCHBOARD_SERVICE_SUBJECTS requires cloudflare_access auth mode and RENDERCASE_SWITCHBOARD_ACCESS_CLIENT_ID")
	}
	for subject := range cfg.SwitchboardServiceSubjects {
		// Service subjects must never be mistaken for a Cloudflare Access person or service token.
		if !validServiceSubject.MatchString(subject) || strings.HasPrefix(subject, "cloudflare_access:") {
			return fmt.Errorf("invalid Switchboard service subject %q", subject)
		}
		if _, admin := cfg.AdminSubjects[subject]; admin {
			return fmt.Errorf("switchboard service subject %q cannot be an admin subject", subject)
		}
	}
	return nil
}

func validateCFAccess(teamDomain, audience string) error {
	if teamDomain == "" || audience == "" {
		return errors.New("missing Cloudflare Access team domain or AUD in cloudflare_access auth mode")
	}
	u, err := url.Parse(teamDomain)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return errors.New("RENDERCASE_CF_ACCESS_TEAM_DOMAIN must be an HTTPS origin")
	}
	return nil
}

func prefixes(value string) ([]netip.Prefix, error) {
	values := csv(value)
	out := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			addr, addrErr := netip.ParseAddr(value)
			if addrErr != nil {
				return nil, fmt.Errorf("invalid IP or CIDR %q", value)
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		out = append(out, prefix.Masked())
	}
	return out, nil
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func requiredURL(name string) (*url.URL, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil, fmt.Errorf("%s is required", name)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("%s must be an absolute URL", name)
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return u, nil
}

func isLoopbackURL(u *url.URL) bool {
	h := strings.ToLower(u.Hostname())
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func envDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func envInt(name string, fallback int) (int, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", name)
	}
	return n, nil
}

func envInt64(name string, fallback int64) (int64, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", name)
	}
	return n, nil
}

func envDuration(name string, fallback time.Duration) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration", name)
	}
	return d, nil
}

func envBool(name string, fallback bool) (bool, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", name)
	}
	return parsed, nil
}

func csv(raw string) []string {
	var values []string
	for _, value := range strings.Split(raw, ",") {
		if value = strings.TrimSpace(value); value != "" {
			values = append(values, value)
		}
	}
	return values
}

// agentSubjects combines the configured agent identities with the gateway's
// service client. A call the gateway makes without naming a person is an
// unattended workload, so it is an agent too.
func agentSubjects(raw, gateway string) map[string]struct{} {
	set := csvSet(raw)
	if gateway = strings.TrimSpace(gateway); gateway != "" {
		set[gateway] = struct{}{}
	}
	return set
}

func csvSet(raw string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, value := range csv(raw) {
		set[value] = struct{}{}
	}
	return set
}

// Publisher and recipient keys are exact stored identity subjects, never emails.
func parsePublisherViewers(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var mappings map[string]string
	if err := json.Unmarshal([]byte(raw), &mappings); err != nil || mappings == nil {
		return nil, errors.New("RENDERCASE_PUBLISHER_VIEWERS must be a JSON object mapping publisher subjects to viewer subjects")
	}
	for publisher, viewer := range mappings {
		if strings.TrimSpace(publisher) == "" || strings.TrimSpace(viewer) == "" || publisher != strings.TrimSpace(publisher) || viewer != strings.TrimSpace(viewer) || publisher == viewer {
			return nil, errors.New("RENDERCASE_PUBLISHER_VIEWERS requires distinct, nonempty subjects without surrounding whitespace")
		}
	}
	return mappings, nil
}
