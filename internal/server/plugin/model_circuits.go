package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/orchestrator"
)

const (
	GrantModelCircuit = "apply_model_circuit_breaker"
	tidegateID        = "syh1906.tidegate"
)

// Only one policy can own the primary selection for a request. The package
// supplies the defaults, never a route, a script or an outbound grant.
func validateCircuitManifest(manifest *objects.PluginManifest) error {
	if manifest.ID != tidegateID && !slices.Contains(manifest.Permissions, GrantModelCircuit) {
		return nil
	}
	if manifest.ID != tidegateID || !slices.Equal(manifest.Permissions, []string{GrantModelCircuit}) ||
		manifest.UI != nil || manifest.Hooks != nil || len(manifest.Events) != 0 || len(manifest.Network) != 0 {
		return errors.New("model circuit policy requires a dedicated Tidegate manifest")
	}
	schema := manifest.ConfigSchema
	if schema == nil || len(schema.Properties) != 4 || !slices.Contains(schema.Required, "routes") {
		return errors.New("Tidegate requires routes and three circuit settings")
	}
	routes := schema.Properties["routes"]
	if routes.Type != "string" || routes.Format != "" || routes.Default != nil || len(routes.Enum) > 0 {
		return errors.New("routes must be a string without preset routes")
	}
	for _, key := range []string{"windowSeconds", "threshold", "cooldownMinutes"} {
		prop := schema.Properties[key]
		if prop.Type != "integer" || prop.Default == nil || prop.Format != "" {
			return fmt.Errorf("expected integer default for %s", key)
		}
	}
	return nil
}

func circuitPolicy(manifest *objects.PluginManifest, config map[string]any) (orchestrator.ModelCircuitPolicy, error) {
	routes, ok := config["routes"].(string)
	if !ok || routes == "" {
		return nil, errors.New("Tidegate requires model routes")
	}
	values := map[string]any{"routes": json.RawMessage(routes)}
	for key, field := range manifest.ConfigSchema.Properties {
		if key == "routes" {
			continue
		}
		value, ok := config[key]
		if !ok {
			value = field.Default
		}
		values[key] = value
	}
	data, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("invalid model routes: %w", err)
	}
	return orchestrator.ParseModelCircuitPolicy(data)
}

func authorizedCircuits(manifest *objects.PluginManifest, granted []string, config map[string]any, prev *LoadedPlugin) (orchestrator.ModelCircuitPolicy, error) {
	if manifest.ID != tidegateID {
		return nil, nil
	}
	if err := validateCircuitManifest(manifest); err != nil {
		return nil, err
	}
	if !slices.Contains(granted, GrantModelCircuit) {
		return nil, errors.New("Tidegate requires explicit permission: " + GrantModelCircuit)
	}
	policy, err := circuitPolicy(manifest, config)
	if err != nil {
		return nil, err
	}
	if prev != nil {
		policy.ReuseUnchangedRoutes(prev.circuits)
	}
	return policy, nil
}

func (m *Manager) ModelCircuitStatuses(id int) []*orchestrator.ModelCircuitStatus {
	item := m.current().ByID(id)
	if item == nil || item.circuits == nil {
		return []*orchestrator.ModelCircuitStatus{}
	}
	return item.circuits.Snapshot()
}

func (g *Generation) modelCircuits() orchestrator.ModelCircuitPolicy {
	if item := g.ByPluginID(tidegateID); item != nil {
		return item.circuits
	}
	return nil
}
