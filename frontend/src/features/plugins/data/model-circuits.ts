import { z } from 'zod';
import type { Plugin } from './plugins';

export const CIRCUIT_GRANT = 'apply_model_circuit_breaker';
export const parameters = ['windowSeconds', 'threshold', 'cooldownMinutes'] as const;
export const laneFields = ['apiKeyId', 'primaryChannelId', 'fallbackChannelId'] as const;
const id = z.number().int().positive();
const lane = z.object({ apiKeyId: id, primaryChannelId: id, fallbackChannelId: id }).strict();
const model = z.string().trim().min(1);
const route = z.object({
  model,
  primary: z.array(model).min(1),
  fallback: z.array(model).nullish().transform((value) => value ?? []),
  nativeRetries: z.boolean().nullish().transform((value) => value ?? false),
  lanes: z.array(lane).min(1),
}).strict();
const routes = z.array(route).min(1);
const legacy = z.object({ stateDir: z.string().optional(), routes }).strict();

export type CircuitRoute = z.infer<typeof route>;
export type CircuitLane = z.infer<typeof lane>;
export type CircuitDraft = Record<(typeof parameters)[number], string> & { routes: CircuitRoute[] };

export function emptyLane(): CircuitLane {
  return { apiKeyId: 0, primaryChannelId: 0, fallbackChannelId: 0 };
}

export function emptyRoute(): CircuitRoute {
  return { model: '', primary: [], fallback: [], nativeRetries: false, lanes: [emptyLane()] };
}

export function readCircuitDraft(plugin: Pick<Plugin, 'configFields' | 'config'>): CircuitDraft {
  const value = (key: (typeof parameters)[number]) => {
    const field = plugin.configFields.find((item) => item.name === key);
    return String(plugin.config[key] ?? field?.defaultJSON ?? '');
  };
  return {
    windowSeconds: value('windowSeconds'),
    threshold: value('threshold'),
    cooldownMinutes: value('cooldownMinutes'),
    routes: plugin.config.routes === undefined ? [] : routes.parse(JSON.parse(String(plugin.config.routes))),
  };
}

export function importCircuitRoutes(text: string) {
  return legacy.parse(JSON.parse(text));
}

export function checkRoutes(input: CircuitRoute[]) {
  const result = routes.safeParse(input);
  if (!result.success) return 'incomplete';
  const names = new Set<string>();
  for (const rule of result.data) {
    const allModels = [...rule.primary, ...rule.fallback];
    if (names.has(rule.model) || new Set(allModels).size !== allModels.length) return 'duplicateModels';
    names.add(rule.model);
    if (rule.nativeRetries && rule.primary.length !== 1) return 'onePrimary';
    const used = new Set<string>();
    for (const item of rule.lanes) {
      const front = `${item.apiKeyId}/${item.primaryChannelId}`;
      const base = `${item.apiKeyId}/${item.fallbackChannelId}`;
      if (front === base && !rule.nativeRetries) return 'separateChannels';
      if (used.has(front) || used.has(base)) return 'duplicateChannels';
      used.add(front);
      used.add(base);
    }
  }
}

export function circuitSettings(draft: CircuitDraft) {
  return {
    windowSeconds: Number(draft.windowSeconds),
    threshold: Number(draft.threshold),
    cooldownMinutes: Number(draft.cooldownMinutes),
    routes: JSON.stringify(routes.parse(draft.routes)),
  };
}
