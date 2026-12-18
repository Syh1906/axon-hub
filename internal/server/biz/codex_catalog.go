package biz

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer/openai/codex"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

var errCodexMetadataUnavailable = errors.New("complete Codex metadata is not configured")

const (
	codexCatalogMaxBytes = 1 << 20
	// Codex allows five seconds including transport and decoding. Leave time
	// for model filtering, serialization and the client-to-gateway connection.
	codexCatalogRefreshTimeout = 3 * time.Second
)

type codexCatalogCache struct {
	models  map[string]map[string]any
	err     error
	expires time.Time
}

// CodexCatalogService keeps provider metadata separate from public model admission.
// Raw metadata is preserved: new client-specific fields must not be lost in a Go DTO.
type CodexCatalogService struct {
	models   *ModelService
	channels *ChannelService
	mu       sync.Mutex
	cache    map[string]codexCatalogCache
	flight   singleflight.Group
}

func NewCodexCatalogService(models *ModelService, channels *ChannelService) *CodexCatalogService {
	return &CodexCatalogService{models: models, channels: channels, cache: make(map[string]codexCatalogCache)}
}

// A single catalog serves both Responses transports. Discard an association
// only if its condition excludes both even before a request body is known.
func excludesCodexRequests(assoc *objects.ModelAssociation) bool {
	when := assoc.When
	if when == nil || !when.Enabled || when.Condition == nil {
		return false
	}
	for _, format := range []llm.APIFormat{llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseWebSocket} {
		known, allowed := objects.EvaluateProtocolCondition(when.Condition, format.String())
		if !known || allowed {
			return false
		}
	}
	return true
}

func (s *CodexCatalogService) Models(ctx context.Context, version string) ([]byte, int, error) {
	visible, err := s.models.ListEnabledModels(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("cannot read models permitted by this API key: %w", err)
	}
	channels := make(map[int]*Channel)
	allChannels := s.channels.GetEnabledChannels()
	for _, ch := range allChannels {
		channels[ch.ID] = ch
	}
	// Protocol admission is additional to the key's model/channel scope.
	// Apply it before profile selection so denied routes cannot publish a
	// model, constrain a visible sibling, or turn an empty catalog into an error.
	allowed := visible[:0]
	for _, m := range visible {
		if slices.ContainsFunc(m.associations, excludesCodexRequests) {
			associations := slices.DeleteFunc(slices.Clone(m.associations), excludesCodexRequests)
			m.Connections = MatchConnectionsForModel(associations, m.discoveryChannels, m.TargetID)
		}
		m.Connections = slices.DeleteFunc(slices.Clone(m.Connections), func(c *ModelChannelConnection) bool {
			ch := channels[c.Channel.ID]
			if ch == nil {
				return true
			}
			settings := ch.Settings
			return settings != nil && !settings.ProtocolPolicy.AllowsClient(llm.APIFormatOpenAIResponse)
		})
		if len(m.Connections) > 0 {
			allowed = append(allowed, m)
		}
	}
	visible = allowed
	// Model definitions may be shared by routes for the same actual model.
	// Source discovery does not grant access to those routes: m.Connections stays
	// scoped to the caller and is used separately for capability intersection.
	var connections []*ModelChannelConnection
	sourceConnections := make(map[string][]*ModelChannelConnection)
	definitions := make(map[string]*codexDefinition)
	definitionErrors := make(map[string]error)
	systemSettings := s.models.modelSettingsOrDefault(ctx)
	for _, m := range visible {
		if settings := m.ConfiguredModel.Settings; settings != nil && len(settings.CodexCatalog) > 0 && string(settings.CodexCatalog) != "null" {
			definitions[m.ID], definitionErrors[m.ID] = decodeCodexDefinition(settings.CodexCatalog)
		}
		definition := definitions[m.ID]
		if m.ConfiguredModel.Type == model.TypeChat && definitionErrors[m.ID] == nil && (definition == nil || definition.Mode == "inherit") {
			matched := MatchConnectionsForModel(EffectiveModelAssociationsForRequest(systemSettings, m.ConfiguredModel, m.TargetID), allChannels, m.TargetID)
			sourceConnections[m.ID] = matched
			connections = append(connections, matched...)
		}
	}
	pins := make(map[string]bool)
	for _, m := range visible {
		if _, automatic := sourceConnections[m.ID]; !automatic {
			continue
		}
		pin := ""
		if d := definitions[m.ID]; d != nil {
			pin = d.SnapshotVersion
		}
		pins[pin] = true
	}
	sources, snapshots := s.fetchCatalogInputs(ctx, connections, channels, version, pins)
	result := make([]map[string]any, 0, len(visible))
	omitted := 0
	for _, m := range visible {
		if m.ConfiguredModel.Type != model.TypeChat {
			continue
		}
		definition, definitionErr := definitions[m.ID], definitionErrors[m.ID]
		if definitionErr != nil || (definition != nil && definition.Mode != "inherit") {
			var merged map[string]any
			if definitionErr == nil {
				merged, definitionErr = definition.catalogModel(ctx, m, channels, true)
			}
			if definitionErr == nil {
				definitionErr = checkCodexClientVersion(merged, version)
			}
			if definitionErr != nil {
				omitted++
				log.Warn(ctx, "Codex model omitted", log.String("model", m.ID), log.String("reason", definitionErr.Error()))
				continue
			}
			result = append(result, merged)
			continue
		}
		pin := ""
		if definition != nil {
			pin = definition.SnapshotVersion
		}
		if pin != "" && snapshots[pin] == nil {
			omitted++
			log.Warn(ctx, "Codex pinned snapshot unavailable", log.String("model", m.ID), log.String("version", pin))
			continue
		}
		merged, err := automaticCodexModel(ctx, m, sourceConnections[m.ID], sources, channels, version, snapshots[pin], definition)
		if err == nil {
			err = checkCodexClientVersion(merged, version)
		}
		if err != nil {
			if errors.Is(err, errCodexMetadataUnavailable) {
				log.Debug(ctx, "Codex model has no configured metadata", log.String("model", m.ID))
			} else {
				log.Warn(ctx, "Codex model omitted", log.String("model", m.ID), log.String("reason", err.Error()))
			}
			omitted++
			continue
		}
		result = append(result, merged)
	}
	if len(result) == 0 && omitted > 0 {
		return nil, omitted, fmt.Errorf("no complete Codex metadata for permitted models; associated channels must provide metadata for the actual model, or configure a manual model definition")
	}
	body, err := json.Marshal(map[string]any{"models": result})
	if len(body) > codexCatalogMaxBytes {
		return nil, omitted, fmt.Errorf("filtered Codex catalog exceeds 1 MiB; narrow the API key model list")
	}
	return body, omitted, err
}

func checkCodexClientVersion(model map[string]any, version string) error {
	if minimum, _ := model["minimal_client_version"].(string); minimum != "" &&
		(!validCodexSnapshotVersion(version) || !validCodexSnapshotVersion(minimum) || compareCodexVersions(version, minimum) < 0) {
		return fmt.Errorf("model requires Codex %s or later", minimum)
	}
	return nil
}

// Public snapshot discovery and authenticated provider catalogs share a deadline
// but run independently, so an unavailable GitHub release cannot consume the
// provider's refresh budget or hide unrelated third-party models.
func (s *CodexCatalogService) fetchCatalogInputs(ctx context.Context, connections []*ModelChannelConnection, channels map[int]*Channel, version string, pins map[string]bool) (map[int]map[string]map[string]any, map[string]*codexSnapshot) {
	ctx, cancel := context.WithTimeout(ctx, codexCatalogRefreshTimeout)
	defer cancel()
	snapshots := make(map[string]*codexSnapshot)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error(ctx, "Codex snapshot refresh panicked", log.Any("panic", recovered))
			}
		}()
		for pin := range pins {
			snapshots[pin] = s.models.codexSnapshots.Load(ctx, version, pin)
		}
	}()
	sources := s.fetchCatalogSources(ctx, connections, channels, version)
	<-done
	return sources, snapshots
}

func codexCatalogEndpoint(ch *Channel) objects.ChannelEndpoint {
	var ep objects.ChannelEndpoint
	// Explicit catalog metadata wins over a default endpoint. Prefer HTTP when
	// both Responses transports declare a catalog, preserving the existing rule.
selectEndpoint:
	for _, format := range []string{llm.APIFormatOpenAIResponse.String(), llm.APIFormatOpenAIResponseWebSocket.String()} {
		for _, candidate := range ch.ResolveEndpoints() {
			if candidate.APIFormat != format {
				continue
			}
			if ep.APIFormat == "" {
				ep = candidate
			}
			if candidate.CatalogURL != "" || (len(candidate.CatalogJSON) > 0 && string(candidate.CatalogJSON) != "null") {
				ep = candidate
				break selectEndpoint
			}
		}
	}
	return ep
}

func (s *CodexCatalogService) channelCatalog(ctx context.Context, ch *Channel, version string) (map[string]map[string]any, error) {
	ep := codexCatalogEndpoint(ch)
	if len(ep.CatalogJSON) > 0 && string(ep.CatalogJSON) != "null" {
		return parseCodexCatalogEntries(ep.CatalogJSON, true)
	}
	if ep.APIFormat == "" {
		return nil, nil
	}
	u, err := url.Parse(codexCatalogURL(ch, ep))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("invalid catalog URL")
	}
	q := u.Query()
	q.Set("client_version", version)
	u.RawQuery = q.Encode()
	headers := make(http.Header)
	if provider, ok := ch.Outbounds[ep.APIFormat].(*codex.OutboundTransformer); ok {
		creds, err := provider.TokenProvider().Get(ctx)
		if err != nil {
			return nil, fmt.Errorf("catalog authentication unavailable")
		}
		headers.Set("Authorization", "Bearer "+creds.AccessToken)
		if account := codex.ExtractChatGPTAccountIDFromJWT(creds.AccessToken); account != "" {
			headers.Set("ChatGPT-Account-ID", account)
		}
	} else {
		if ch.apiKeyOverride == "" && len(ch.cachedEnabledAPIKeys) == 0 {
			return nil, fmt.Errorf("channel does not provide API key authentication for the catalog; configure catalog JSON")
		}
		headers.Set("Authorization", "Bearer "+getAPIKeyProvider(ch).Get(ctx))
	}
	headers.Set("Accept", "application/json")
	identity, _ := json.Marshal(headers)
	key := fmt.Sprintf("%d:%s:%x", ch.ID, u.String(), sha256.Sum256(identity))
	s.mu.Lock()
	cached, found := s.cache[key]
	s.mu.Unlock()
	if found && time.Now().Before(cached.expires) {
		return cached.models, cached.err
	}
	value, err, _ := s.flight.Do(key, func() (any, error) {
		fetchCtx, cancel := context.WithTimeout(ctx, codexCatalogRefreshTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("invalid catalog request")
		}
		req.Header = headers
		client := *ch.HTTPClient.GetNativeClient()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("catalog connection failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("catalog returned HTTP %d", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, codexCatalogMaxBytes+1))
		if err != nil {
			return nil, fmt.Errorf("catalog read failed")
		}
		models, parseErr := parseRemoteCodexCatalog(body)
		if errors.Is(parseErr, errCodexPlainModelList) {
			parseErr = nil // A valid ordinary model list declares no Codex metadata.
		}
		if parseErr != nil && !errors.Is(parseErr, errCodexInvalidEntries) {
			return nil, parseErr
		}
		ttl := catalogCacheTTL(resp.Header)
		if ttl > 0 {
			s.mu.Lock()
			for k, item := range s.cache {
				if time.Now().After(item.expires) {
					delete(s.cache, k)
				}
			}
			if len(s.cache) >= 128 {
				for k := range s.cache {
					delete(s.cache, k)
					break
				}
			}
			// An ordinary OpenAI list is a valid response without Codex metadata.
			// Cache that fact under the same identity/version and freshness rules.
			// Partial catalogs retain invalid-entry diagnostics with their valid data;
			// authentication, transport and malformed-response errors stay uncached.
			s.cache[key] = codexCatalogCache{models: models, err: parseErr, expires: time.Now().Add(ttl)}
			s.mu.Unlock()
		}
		return models, parseErr
	})
	if err != nil && !errors.Is(err, errCodexInvalidEntries) {
		return nil, err
	}
	models, ok := value.(map[string]map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected Codex catalog result type %T", value)
	}
	return models, err
}

func codexCatalogURL(ch *Channel, ep objects.ChannelEndpoint) string {
	if ep.CatalogURL != "" {
		return ep.CatalogURL
	}
	base := ep.BaseURL
	if base == "" {
		base = ch.BaseURL
	}
	exactBase := strings.HasSuffix(base, "#")
	base = httpModelsBaseURL(strings.TrimRight(base, "#/"))
	// OpenAI's public model list is not a Codex catalog. Only the explicit
	// official endpoint uses OpenAI's documented catalog; proxy keys stay local.
	if (ch.Type == channel.TypeOpenai || ch.Type == channel.TypeOpenaiResponses) &&
		(base == "https://api.openai.com" || base == "https://api.openai.com/v1") {
		return "https://chatgpt.com/backend-api/codex/models"
	}
	if ch.Type == channel.TypeCodex {
		if base == "" || base == "https://chatgpt.com" {
			base = "https://chatgpt.com/backend-api/codex"
		}
		return base + "/models"
	}
	if !strings.HasSuffix(base, "/v1") && !exactBase {
		base += "/v1"
	}
	return base + "/models"
}

func catalogCacheTTL(h http.Header) time.Duration {
	control := strings.ToLower(h.Get("Cache-Control"))
	if strings.Contains(control, "no-store") || strings.Contains(control, "no-cache") {
		return 0
	}
	ttl := 5 * time.Minute
	for _, part := range strings.Split(control, ",") {
		if seconds, ok := strings.CutPrefix(strings.TrimSpace(part), "max-age="); ok {
			if n, err := strconv.Atoi(strings.Trim(seconds, `"`)); err == nil {
				ttl = min(ttl, time.Duration(max(n, 0))*time.Second)
			}
		}
	}
	if age, err := strconv.Atoi(h.Get("Age")); err == nil {
		ttl -= time.Duration(age) * time.Second
	}
	return max(ttl, 0)
}

// Bound the whole refresh, rather than paying a timeout for every candidate.
func (s *CodexCatalogService) fetchCatalogSources(ctx context.Context, connections []*ModelChannelConnection, channels map[int]*Channel, version string) map[int]map[string]map[string]any {
	ctx, cancel := context.WithTimeout(ctx, codexCatalogRefreshTimeout)
	defer cancel()
	result := make(map[int]map[string]map[string]any)
	seen := make(map[int]bool)
	var sources []*Channel
	for _, connection := range connections {
		id := connection.Channel.ID
		if seen[id] || channels[id] == nil {
			continue
		}
		seen[id] = true
		sources = append(sources, channels[id])
	}
	// Ordinary /v1/models probes must not occupy every slot ahead of explicit
	// catalogs. This changes fetch order, not model/profile selection priority.
	slices.SortStableFunc(sources, func(a, b *Channel) int {
		return codexCatalogSourcePriority(a) - codexCatalogSourcePriority(b)
	})
	var mu sync.Mutex
	var group errgroup.Group
	group.SetLimit(4)
	for _, ch := range sources {
		group.Go(func() error {
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Error(ctx, "catalog refresh panicked", log.Any("panic", recovered))
				}
			}()
			models, err := s.channelCatalog(ctx, ch, version)
			if errors.Is(err, errCodexInvalidEntries) {
				log.Warn(ctx, "Codex catalog contains invalid model definitions", log.Int("channel_id", ch.ID), log.String("reason", err.Error()))
			} else if err != nil {
				log.Warn(ctx, "Codex catalog source unavailable", log.Int("channel_id", ch.ID), log.String("reason", err.Error()))
			}
			mu.Lock()
			result[ch.ID] = models
			mu.Unlock()
			return nil
		})
	}
	_ = group.Wait()
	return result
}

func codexCatalogSourcePriority(ch *Channel) int {
	ep := codexCatalogEndpoint(ch)
	if ep.APIFormat == "" {
		return 2
	}
	if len(ep.CatalogJSON) > 0 && string(ep.CatalogJSON) != "null" {
		return 0
	}
	if ep.CatalogURL != "" || ch.Type == channel.TypeCodex ||
		codexCatalogURL(ch, ep) == "https://chatgpt.com/backend-api/codex/models" {
		return 1
	}
	return 2
}
