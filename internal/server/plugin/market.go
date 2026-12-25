package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/samber/lo"
	"golang.org/x/sync/singleflight"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/build"
	"github.com/looplj/axonhub/internal/ent"
	entplugin "github.com/looplj/axonhub/internal/ent/plugin"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
)

type MarketSource string

const (
	MarketUpstream MarketSource = "UPSTREAM"
	MarketSyh1906  MarketSource = "SYH1906"

	MarketIndexURL        = "https://raw.githubusercontent.com/looplj/axonhub/unstable/plugins/registry.json"
	Syh1906MarketIndexURL = "https://raw.githubusercontent.com/Syh1906/axon-hub-plugins/main/registry.json"
	marketIDPrefix        = "syh1906."

	// fork.55 和 fork.56 已能授权熔断，但尚未修复重试选路。市场按宿主能力筛选版本。
	tidegateMarketCapability = "model_circuit_breaker_v2"

	marketIndexMaxBytes = 1 << 20
	marketIndexTTL      = 5 * time.Minute
	marketFetchTimeout  = 15 * time.Second
)

type MarketListing struct {
	Entries       []*MarketEntry
	FailedSources []MarketSource
}

// MarketEntry is one compatible plugin from a fixed index.
// Only the highest compatible version is offered. UpdateFrom is the installed
// version when that version is older than the offer, or when it is not valid
// semver and differs from the offer. Equal versions and newer installs leave
// UpdateFrom empty. InstalledVersion is empty when the plugin is not installed.
type MarketEntry struct {
	Source           MarketSource
	ID               string
	Name             string
	Description      string
	Version          string
	AxonhubVersion   string
	InstalledVersion *string
	UpdateFrom       *string
}

// marketIndexCache is a successful index response. Failures are not stored.
type marketIndexCache struct {
	fetchedAt time.Time
	index     *marketIndexData
}

type marketVersion struct {
	Version        string
	URL            string
	SHA256         string
	AxonhubVersion string
}

type marketOffer struct {
	ID          string
	Name        string
	Description string
	Best        marketVersion
	sem         *semver.Version
}

type marketIndexData struct {
	source   MarketSource
	offers   []*marketOffer
	versions map[string][]marketVersion
	// 原版本不再兼容当前宿主时，仍需核对已安装包的来源。
	published map[string]map[string]string
}

// SetMarketClient injects the HTTP client used for the index and packages.
// A nil client uses the default transport.
func (m *Manager) SetMarketClient(client *http.Client) {
	m.marketMu.Lock()
	defer m.marketMu.Unlock()
	m.marketHTTP = client
}

// SetMarketClock injects the clock used for the index cache. A nil clock uses time.Now.
func (m *Manager) SetMarketClock(now func() time.Time) {
	m.marketMu.Lock()
	defer m.marketMu.Unlock()
	m.marketNow = now
}

// MarketCatalog preserves the upstream-only query for older clients.
func (m *Manager) MarketCatalog(ctx context.Context) ([]*MarketEntry, error) {
	listing, err := m.marketCatalog(ctx, MarketUpstream)
	if err != nil {
		return nil, err
	}
	return listing.Entries, nil
}

func (m *Manager) CombinedMarketCatalog(ctx context.Context) (*MarketListing, error) {
	return m.marketCatalog(ctx, MarketUpstream, MarketSyh1906)
}

func (m *Manager) marketCatalog(ctx context.Context, sources ...MarketSource) (*MarketListing, error) {
	// 同时发起请求，按固定来源顺序展示，避免网络延迟改变卡片位置。
	pending := make([]<-chan singleflight.Result, len(sources))
	for i, source := range sources {
		pending[i] = m.loadMarketIndex(ctx, source)
	}
	installed, err := m.installedMarketVersions(ctx)
	if err != nil {
		return nil, err
	}
	listing := &MarketListing{}
	var failures []error
	for i, result := range pending {
		index, err := awaitMarketIndex(ctx, result)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			failures = append(failures, fmt.Errorf("%s: %w", sources[i], err))
			listing.FailedSources = append(listing.FailedSources, sources[i])
			continue
		}
		for _, offer := range index.offers {
			entry := &MarketEntry{
				Source:         index.source,
				ID:             offer.ID,
				Name:           offer.Name,
				Description:    offer.Description,
				Version:        offer.Best.Version,
				AxonhubVersion: offer.Best.AxonhubVersion,
			}
			if current, ok := installed[offer.ID]; ok {
				entry.InstalledVersion = lo.ToPtr(current.Version)
				if index.canUpgrade(current.PluginID, current.Version, current.PackageSha256) {
					entry.UpdateFrom = marketUpdateFrom(current.Version, offer.Best.Version)
				}
			}
			listing.Entries = append(listing.Entries, entry)
		}
	}
	if len(failures) == len(sources) {
		return nil, errors.Join(failures...)
	}
	for _, failure := range failures {
		log.Warn(ctx, "plugin market source unavailable", log.Cause(failure))
	}
	return listing, nil
}

func (data *marketIndexData) canUpgrade(id, version, digest string) bool {
	return data.source == MarketUpstream || (digest != "" && data.published[id][version] == digest)
}

func (m *Manager) InstallFromMarket(ctx context.Context, pluginID, version string, submitted, submittedNetwork *[]string) (*InstallResult, []byte, error) {
	return m.InstallFromMarketSource(ctx, MarketUpstream, pluginID, version, submitted, submittedNetwork)
}

// InstallFromMarketSource resolves the exact version in the selected index, including on grant confirmation.
func (m *Manager) InstallFromMarketSource(ctx context.Context, source MarketSource, pluginID, version string, submitted, submittedNetwork *[]string) (*InstallResult, []byte, error) {
	index, err := awaitMarketIndex(ctx, m.loadMarketIndex(ctx, source))
	if err != nil {
		return nil, nil, err
	}
	match, ok := index.find(pluginID, version)
	if !ok {
		return nil, nil, fmt.Errorf("plugin %q version %q is not available in the market index %s", pluginID, version, source)
	}
	body, err := m.fetchMarket(ctx, match.URL, MaxPackageBytes)
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != match.SHA256 {
		return nil, nil, fmt.Errorf("market package sha256 does not match the index for plugin %q version %q", pluginID, version)
	}
	pkg, err := ParsePackage(body)
	if err != nil {
		return nil, nil, err
	}
	if pkg.Manifest.ID != pluginID || pkg.Manifest.Version != match.Version {
		return nil, nil, fmt.Errorf("market package manifest does not match plugin %q version %q", pluginID, version)
	}
	result, err := m.installPackage(ctx, body, pkg, submitted, submittedNetwork, index)
	if err != nil {
		return nil, nil, err
	}
	return result, body, nil
}

func awaitMarketIndex(ctx context.Context, pending <-chan singleflight.Result) (*marketIndexData, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-pending:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.(*marketIndexData), nil
	}
}

func (m *Manager) loadMarketIndex(ctx context.Context, source MarketSource) <-chan singleflight.Result {
	return m.marketFlight.DoChan(string(source), func() (any, error) {
		var address string
		switch source {
		case MarketUpstream:
			address = MarketIndexURL
		case MarketSyh1906:
			address = Syh1906MarketIndexURL
		default:
			return nil, fmt.Errorf("unknown plugin market source %q", source)
		}

		m.marketMu.Lock()
		cached, ok := m.marketCache[source]
		m.marketMu.Unlock()
		if age := m.marketTime().Sub(cached.fetchedAt); ok && age >= 0 && age < marketIndexTTL {
			return cached.index, nil
		}

		// 多个页面共享同一次读取，各调用方可独立取消等待。
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), marketFetchTimeout)
		defer cancel()
		body, err := m.fetchMarket(fetchCtx, address, marketIndexMaxBytes)
		if err != nil {
			return nil, err
		}
		index, err := parseMarketIndex(source, body, build.Version)
		if err != nil {
			return nil, err
		}
		entry := marketIndexCache{fetchedAt: m.marketTime(), index: index}
		m.marketMu.Lock()
		if m.marketCache == nil {
			m.marketCache = make(map[MarketSource]marketIndexCache)
		}
		m.marketCache[source] = entry
		m.marketMu.Unlock()
		return index, nil
	})
}

func (m *Manager) marketTime() time.Time {
	m.marketMu.Lock()
	now := m.marketNow
	m.marketMu.Unlock()
	if now == nil {
		return time.Now()
	}
	return now()
}

func (m *Manager) marketClient() *http.Client {
	m.marketMu.Lock()
	base := m.marketHTTP
	m.marketMu.Unlock()
	transport := http.DefaultTransport
	if base != nil && base.Transport != nil {
		transport = base.Transport
	}
	return &http.Client{
		Timeout:       marketFetchTimeout,
		Transport:     transport,
		CheckRedirect: allowGitHubMarketRedirect,
	}
}

// allowGitHubMarketRedirect follows the Release asset hop from github.com to
// release-assets.githubusercontent.com. Every other target is refused so a
// registry URL cannot send the hub to an arbitrary host.
func allowGitHubMarketRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 || len(via) >= 10 {
		return errors.New("market fetch stopped after 10 redirects")
	}
	if !githubMarketURL(via[len(via)-1].URL) || !githubMarketURL(req.URL) {
		return errors.New("market fetch does not follow redirects")
	}
	return nil
}

func githubMarketURL(raw *url.URL) bool {
	if raw == nil || raw.Scheme != "https" {
		return false
	}
	return githubMarketHost(raw.Hostname())
}

func githubMarketHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "github.com" || host == "githubusercontent.com" {
		return true
	}
	return strings.HasSuffix(host, ".github.com") || strings.HasSuffix(host, ".githubusercontent.com")
}

func (m *Manager) fetchMarket(ctx context.Context, rawURL string, limit int) ([]byte, error) {
	if err := validateMarketURL(rawURL); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("market request: %w", err)
	}
	resp, err := m.marketClient().Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, fmt.Errorf("fetch market url: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("market fetch returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("read market response: %w", err)
	}
	if len(body) > limit {
		return nil, fmt.Errorf("market response exceeds %d bytes", limit)
	}
	return body, nil
}

func validateMarketURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return errors.New("market url must use https")
	}
	return nil
}

func (m *Manager) installedMarketVersions(ctx context.Context) (map[string]*ent.Plugin, error) {
	ctx = authz.WithSystemBypass(ctx, pluginBypassReason)
	rows, err := m.client(ctx).Plugin.Query().
		Select(entplugin.FieldPluginID, entplugin.FieldVersion, entplugin.FieldPackageSha256).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query installed plugin versions: %w", err)
	}
	installed := make(map[string]*ent.Plugin, len(rows))
	for _, row := range rows {
		if _, exists := installed[row.PluginID]; exists {
			continue
		}
		installed[row.PluginID] = row
	}
	return installed, nil
}

func marketUpdateFrom(installed, offered string) *string {
	installedVer, installedErr := semver.NewVersion(installed)
	offeredVer, offeredErr := semver.NewVersion(offered)
	if installedErr != nil || offeredErr != nil {
		if installed != offered {
			return lo.ToPtr(installed)
		}
		return nil
	}
	if installedVer.LessThan(offeredVer) {
		return lo.ToPtr(installed)
	}
	return nil
}

var marketSlugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
var marketReleasePattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)

func parseMarketIndex(source MarketSource, body []byte, runtime string) (*marketIndexData, error) {
	var envelope struct {
		SchemaVersion json.RawMessage `json:"schemaVersion"`
		Plugins       json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("market index is not valid JSON: %w", err)
	}
	if err := requireMarketSchemaVersion(envelope.SchemaVersion); err != nil {
		return nil, err
	}
	plugins, ok := decodeJSONArray(envelope.Plugins)
	if !ok {
		return nil, errors.New("market index plugins must be an array")
	}
	data := &marketIndexData{
		source:    source,
		versions:  map[string][]marketVersion{},
		published: make(map[string]map[string]string),
	}
	for _, rawPlugin := range plugins {
		id, name, description, versions, keep := decodeMarketPlugin(rawPlugin)
		slug, reserved := strings.CutPrefix(id, marketIDPrefix)
		if !keep || reserved != (source == MarketSyh1906) {
			continue
		}
		if reserved {
			if len(id) > objects.MaxPluginIDLength || !marketSlugPattern.MatchString(slug) {
				continue
			}
			if data.published[id] != nil {
				return nil, fmt.Errorf("duplicate market plugin %q", id)
			}
			data.published[id] = make(map[string]string)
		}
		for _, rawVersion := range versions {
			parsed, sem, accept := decodeMarketVersion(rawVersion, id)
			if !accept {
				continue
			}
			if reserved {
				version := parsed.Version
				expected := fmt.Sprintf("https://github.com/Syh1906/axon-hub-plugins/releases/download/%s-v%s/%s-%s.axplugin", slug, version, slug, version)
				if !marketReleasePattern.MatchString(version) || parsed.URL != expected {
					continue
				}
				if _, exists := data.published[id][version]; exists {
					return nil, fmt.Errorf("duplicate market version %q for plugin %q", version, id)
				}
				data.published[id][version] = parsed.SHA256
			}
			if err := checkAxonhubVersion(parsed.AxonhubVersion, runtime); err != nil {
				continue
			}
			offer := data.offerFor(id, name, description)
			data.versions[id] = append(data.versions[id], parsed)
			if offer.sem == nil || sem.GreaterThan(offer.sem) {
				offer.Name = name
				offer.Description = description
				offer.Best = parsed
				offer.sem = sem
			}
		}
	}
	return data, nil
}

func (data *marketIndexData) offerFor(id, name, description string) *marketOffer {
	for _, offer := range data.offers {
		if offer.ID == id {
			return offer
		}
	}
	offer := &marketOffer{ID: id, Name: name, Description: description}
	data.offers = append(data.offers, offer)
	return offer
}

func (data *marketIndexData) find(pluginID, version string) (marketVersion, bool) {
	for _, item := range data.versions[pluginID] {
		if item.Version == version {
			return item, true
		}
	}
	return marketVersion{}, false
}

func requireMarketSchemaVersion(raw json.RawMessage) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("market index schemaVersion must be 1")
	}
	var version int
	if err := json.Unmarshal(raw, &version); err != nil || version != 1 {
		return errors.New("market index schemaVersion must be 1")
	}
	return nil
}

func decodeJSONArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, false
	}
	return items, true
}

func decodeMarketPlugin(raw json.RawMessage) (string, string, string, []json.RawMessage, bool) {
	var plugin struct {
		ID          string          `json:"id"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Versions    json.RawMessage `json:"versions"`
	}
	if err := json.Unmarshal(raw, &plugin); err != nil {
		return "", "", "", nil, false
	}
	id := strings.TrimSpace(plugin.ID)
	name := strings.TrimSpace(plugin.Name)
	if id == "" || name == "" {
		return "", "", "", nil, false
	}
	versions, ok := decodeJSONArray(plugin.Versions)
	if !ok {
		return "", "", "", nil, false
	}
	return id, name, plugin.Description, versions, true
}

func decodeMarketVersion(raw json.RawMessage, id string) (marketVersion, *semver.Version, bool) {
	var item struct {
		Version        string          `json:"version"`
		URL            string          `json:"url"`
		SHA256         string          `json:"sha256"`
		AxonhubVersion string          `json:"axonhubVersion"`
		Requires       json.RawMessage `json:"requires"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return marketVersion{}, nil, false
	}
	// Older hosts skip versions without a top-level axonhubVersion. Keep
	// the complete requirement nested for capability-dependent releases.
	if id == tidegateID || (strings.HasPrefix(id, marketIDPrefix) && len(item.Requires) != 0) {
		capability := GrantGroupList
		if id == tidegateID {
			capability = tidegateMarketCapability
		}
		var required struct {
			AxonhubVersion string   `json:"axonhubVersion"`
			Capabilities   []string `json:"capabilities"`
		}
		if item.AxonhubVersion != "" || json.Unmarshal(item.Requires, &required) != nil ||
			len(required.Capabilities) != 1 || required.Capabilities[0] != capability {
			return marketVersion{}, nil, false
		}
		item.AxonhubVersion = required.AxonhubVersion
	}
	item.Version = strings.TrimSpace(item.Version)
	item.URL = strings.TrimSpace(item.URL)
	item.SHA256 = strings.TrimSpace(item.SHA256)
	item.AxonhubVersion = strings.TrimSpace(item.AxonhubVersion)
	if item.Version == "" || item.URL == "" || item.SHA256 == "" || item.AxonhubVersion == "" {
		return marketVersion{}, nil, false
	}
	if !validSHA(item.SHA256) || validateMarketURL(item.URL) != nil {
		return marketVersion{}, nil, false
	}
	parsed, err := semver.NewVersion(item.Version)
	if err != nil {
		return marketVersion{}, nil, false
	}
	return marketVersion{
		Version:        item.Version,
		URL:            item.URL,
		SHA256:         item.SHA256,
		AxonhubVersion: item.AxonhubVersion,
	}, parsed, true
}
