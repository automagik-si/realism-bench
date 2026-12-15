export interface TaskItem {
  id: string;
  title: string;
  kind: string;
  tier?: string;
  suite_version?: string;
  duration_s?: number;
  fps?: number;
  summary: string;
  runs: number;
  real_takes: number;
}

export interface HardwareInfo {
  os: string;
  arch: string;
  cpu?: string;
  ram_gib?: number;
  gpu?: string;
  gpu_vram?: string;
}

export interface UsageInfo {
  input_tokens?: number;
  cached_input_tokens?: number;
  output_tokens?: number;
  reasoning_tokens?: number;
  total_tokens?: number;
  cost_usd?: number;
  cost_source?: string; // "harness" | "pricing_table" | "electricity" | "manual" | "hybrid"
  cost_coverage?: string; // "" | "complete" | "partial" | "incomplete"
  is_local?: boolean;
}

export interface EnergyInfo {
  energy_wh?: number;
  suite_energy_wh?: number;
  shared_batch?: boolean;
  avg_watts?: number;
  peak_watts?: number;
  samples?: number;
  kwh_rate_usd?: number;
  electricity_usd?: number;
  source?: string; // "nvidia-smi" | "rapl" | "hwmon" | "power-cmd" | "manual"
}

export interface OrchestrationInfo {
  suite_id?: string;
  suite_concurrency?: number;
  suite_wall_s?: number;
  subagents_spawned?: number;
  max_parallel_subagents?: number;
  parallel_tool_batches?: number;
  tool_calls_total?: number;
  modular_files_created?: number;
  effective_tok_per_s?: number;
  orchestrator_model?: string;
  worker_model?: string;
  verifier_model?: string;
  subagents_succeeded?: number;
  subagents_failed?: number;
  worker_handoffs?: number;
  escalations?: number;
  verifier_rounds?: number;
  verifier_rescues?: number;
  source?: string;
}

export interface RecipeInfo {
  id: string;
  badge?: string;
  status?: string;
  model?: string;
  weights_repo?: string;
  weights_license?: string;
  weights_quant?: string;
  ple_table?: string;
  engine?: string;
  engine_version?: string;
  engine_repo?: string;
  engine_patches?: string[];
  kv_quant?: string;
  context_window?: number;
  parallel_slots?: number;
  spec_decode?: string;
  vision?: boolean;
  hardware_gpus?: string;
  hardware_arch?: string;
  hardware_vram_gib?: number;
  client_harness?: string;
  recipe_card_url?: string;
  profile_url?: string;
  benchmarks_url?: string;
  deploy_cmd?: string;
  agent_prompt?: string;
}

export interface RunMeta {
  id: string;
  task: string;
  suite_version?: string;
  task_version?: string;
  protocol_version?: string;
  user: string;
  harness: string;
  harness_version?: string;
  model: string;
  effort?: string;
  trial_index?: number;
  command?: string;
  started_at: string;
  ended_at: string;
  wall_s: number;
  exit_code: number;
  files_changed: number;
  source_loc: number;
  commits: number;
  hardware: HardwareInfo;
  usage?: UsageInfo | null;
  energy?: EnergyInfo | null;
  orchestration?: OrchestrationInfo | null;
  recipe?: RecipeInfo | null;
  submitted_url?: string;
}

export interface FPSWindow {
  start_s: number;
  end_s: number;
  avg_fps: number;
  p95_frame_ms: number;
  delivered_frames: number;
  stalls: number;
  sim_s_per_wall_s: number;
}

export interface BriefItemResult {
  id: string;
  present: boolean;
}

export interface TemporalSpike {
  frame: number;
  time_s: number;
  tile_mae: number;
}

export interface EvalReport {
  run_id: string;
  task: string;
  suite_version?: string;
  protocol_version?: string;
  evaluated_at: string;
  passed: boolean;
  failure_reason?: string;
  build_sha256?: string;
  eval_seed?: number;
  three_version?: string;

  install_exit: number;
  build_exit: number;
  build_s: number;
  test_exit: number;
  tests_passed: number;
  tests_failed: number;
  http_status: number;

  zero_asset_ok?: boolean | null;
  zero_asset_violations?: string[];
  dep_violations?: string[];
  import_violations?: string[];
  runtime_hook_hits?: string[];
  disallowed_requests?: string[];
  literal_opaque_bytes?: number;
  literal_array_elements?: number;
  first_party_source_bytes?: number;

  console_errors: string[];
  page_errors: string[];
  non_blank_ratio: number;
  desktop_overflow_px: number;
  mobile_overflow_px: number;
  transfer_kib: number;

  rail_ok?: boolean | null;
  determinism_ok?: boolean | null;
  reload_ok?: boolean | null;
  seed_sensitive_ok?: boolean | null;
  parity_ok?: boolean | null;
  counterfactual_ok?: boolean | null;
  motion_ok?: boolean | null;
  offrail_ok?: boolean | null;
  parallax_flag?: boolean;
  max_tile_error?: number;
  step_mode_ok?: boolean | null;

  gpu_adapter?: string;
  renderer?: string;
  software_gl?: boolean;
  avg_fps?: number;
  p95_frame_ms?: number;
  fps_windows?: FPSWindow[];
  realtime?: boolean | null;
  seek_step_ms_p95?: number;

  brief_coverage?: number | null;
  brief_items?: BriefItemResult[];
  temporal_spikes?: TemporalSpike[];

  video_file?: string;
  segment_videos?: string[];
  screenshots?: string[];
  checkpoint_shots?: string[];
  offrail_shots?: string[];
}

export interface CriterionScore {
  id: string;
  score: number;
  weight?: number;
  notes: string;
  evidence?: string[];
}

export interface JudgeReport {
  run_id: string;
  judge_harness: string;
  judge_model: string;
  judged_at: string;
  overall: number | null;
  summary: string;
  strengths?: string[];
  issues?: string[];
  criteria: CriterionScore[];
}

export interface RunScoreSummary {
  scoring_version?: string;
  total: number;
  human: number;
  craft?: number;
  turing?: number;
  gate: number;
  perf: number;
  speed?: number;
  efficiency?: number;
  score_gate?: number;
  score_perf?: number;
  score_craft?: number;
  score_craft_cold?: number;
  score_turing?: number;
  score_speed?: number;
  score_efficiency?: number;
  score_orch?: number;
  score_human?: number;
  score_automation?: number;
  score_low?: number;
  score_high?: number;
  orch?: number;
  craft_source?: string;
  judge_count?: number;
  judge_models?: string[];
  judge_status?: string;
  judge_valid?: boolean;
  judge_score?: number | null;
  wall_valid?: boolean;
  cost_valid?: boolean;
  cost_documented?: boolean;
  cost_effective_usd?: number | null;
  cost_source_raw?: string;
  missing_started_at?: boolean;
  provisional?: boolean;
  eligible?: boolean;
  exclusion_reasons?: string[];
  cost_basis?: string;
  cost_coverage?: string;
  wall_coverage?: string;
  rt_source?: string;
  distinct_voters?: number;
  avg_realism_tier?: number;
  tier_votes?: number;
  fooled_count?: number;
  fooling_total?: number;
  fooling_rate: number;
  fooling_ci_low: number;
  fooling_ci_high: number;
  reality_votes: number;
  vote_cutoff_at?: string;
}

export interface RunBundle {
  meta: RunMeta;
  eval?: EvalReport | null;
  judge?: JudgeReport | null;
  score?: RunScoreSummary | null;
}

export interface RealTake {
  id: string;
  suite_version: string;
  task: string;
  segment?: string;
  video_file: string;
  camera_info?: string;
  license?: string;
}

export interface RealityNextResponse {
  available: boolean;
  all_done?: boolean;
  reason?: string;
  challenge_id?: string;
  suite_version?: string;
  task?: string;
  task_title?: string;
  segment?: string;
  duration_s?: number;
  video_url?: string;
  has_real_takes?: boolean;
  total_clips?: number;
  judged_by_voter?: number;
  remaining?: number;
}

export interface RealityVoteResponse {
  recorded: boolean;
  vote_id: string;
  guess: "real" | "ai";
  realism_tier?: number;
  is_real: boolean;
  correct: boolean;
  clip_id: string;
  run?: RunBundle | null;
  real_take?: RealTake | null;
}

export interface SceneScore {
  id: string;
  label: string;
  tier?: string;
  scoring_version?: string;
  completed: boolean;
  evaluated?: boolean;
  score: number;
  score_human: number;
  score_craft?: number;
  score_craft_cold?: number;
  score_turing?: number;
  score_gate: number;
  score_perf: number;
  score_speed?: number;
  score_efficiency?: number;
  score_orch?: number;
  score_automation?: number;
  score_low?: number;
  score_high?: number;
  craft_source?: string;
  rt_source?: string;
  cost_basis?: string;
  cost_source_raw?: string;
  cost_effective_usd?: number | null;
  wall_valid?: boolean;
  cost_valid?: boolean;
  cost_documented?: boolean;
  judge_valid?: boolean;
  missing_started_at?: boolean;
  missing_reasons?: string[];
  passed: boolean;
  avg_fps?: number | null;
  realtime: boolean;
  wall_s?: number | null;
  cost_usd?: number | null;
  energy_wh?: number | null;
  subagents_spawned?: number;
  max_parallel_subagents?: number;
  modular_files?: number;
  effective_tok_per_s?: number;
  avg_realism_tier?: number;
  tier_votes?: number;
  reality_votes?: number;
  fooled_count?: number;
  distinct_voters?: number;
  judge_score?: number | null;
  judge_model?: string;
  runs: number;
  run_id?: string;
  screenshot_url?: string;
  failure_reason?: string;
}

export interface OutlierCategoryWinner {
  system_key: string;
  model: string;
  effort?: string;
  harness: string;
  provider?: string;
  recipe_badge?: string;
  hardware_gpu?: string;
  parallel_slots?: number;
  context_window?: number;
  latest_run_id?: string;
  selected_run_ids?: string[];
  score: number;
  score_craft: number;
  score_craft_cold?: number;
  score_automation?: number;
  mean_craft_q?: number;
  avg_judge_score?: number | null;
  avg_wall_s?: number;
  max_wall_s?: number;
  suite_wall_verified?: boolean;
  suite_wall_s?: number;
  throughput_per_hour?: number;
  amortized_s?: number;
  overlap?: number;
  total_cost_usd?: number;
  avg_cost_usd?: number;
  total_energy_wh?: number;
  cost_basis?: string;
  cost_source_raw?: string;
  is_local?: boolean;
  is_open_weights?: boolean;
}

export interface OutlierCategory {
  id: string;
  label: string;
  metric: string;
  quality_min?: number;
  provisional: boolean;
  scope: string;
  vote_cutoff_at?: string;
  winners: OutlierCategoryWinner[];
  pareto_count?: number;
}

export interface LeaderboardRow {
  rank: number;
  rank_best: number;
  rank_worst: number;
  competitive?: boolean;
  is_reality?: boolean;
  system_key: string;
  suite_version?: string;
  task: string;
  user: string;
  harness: string;
  harness_version?: string;
  model: string;
  effort?: string;
  provider?: string;
  is_local?: boolean;
  hardware_gpu?: string;

  scoring_version?: string;
  score: number;
  score_human: number;
  score_craft?: number;
  score_craft_cold?: number;
  score_turing?: number;
  score_gate: number;
  score_perf: number;
  score_speed?: number;
  score_efficiency?: number;
  score_orch?: number;
  score_automation?: number;
  score_low?: number;
  score_high?: number;
  craft_source?: string;

  judge_count?: number;
  judge_models?: string[];
  judge_status?: string;
  provisional?: boolean;
  eligible?: boolean;
  exclusion_reasons?: string[];
  cost_basis?: string;
  cost_source_raw?: string;
  cost_coverage?: string;
  wall_coverage?: string;
  suite_wall_verified?: boolean;
  throughput_per_hour?: number;
  amortized_s?: number;
  overlap?: number;
  max_wall_s?: number;
  rt_source?: string;
  distinct_voters?: number;
  mean_craft_q?: number;
  is_open_weights?: boolean;
  pareto_frontier?: boolean;
  badge_scope?: string;
  badges?: string[];
  selected_run_ids?: string[];
  missing_started_at?: boolean;
  total_attempted_cost_usd?: number;
  total_attempted_energy_wh?: number;
  retry_runs_count?: number;

  scenes_completed: number;
  scenes_passed?: number;
  scenes_total: number;
  avg_scene_score: number;
  scene_scores?: SceneScore[];

  avg_realism_tier?: number;
  tier_votes?: number;
  fooled_count?: number;
  fooling_total?: number;
  fooling_rate: number;
  fooling_ci_low: number;
  fooling_ci_high: number;
  reality_votes: number;
  vs_reality_win_rate: number;
  vs_reality_ci_low: number;
  vs_reality_ci_high: number;
  vs_reality_votes: number;
  top_giveaway_cue?: string;

  rating: number;
  ci_half_width: number;
  arena_rank_best?: number;
  arena_rank_worst?: number;
  arena_opponents?: number;
  votes: number;
  wins: number;
  losses: number;
  ties: number;
  both_bad: number;

  runs_count: number;
  pass_rate: number;
  zero_asset_rate: number;
  counterfactual_rate?: number;
  avg_wall_s?: number | null;
  total_wall_s?: number | null;
  suite_wall_s?: number;
  parallel_speedup?: number;

  avg_subagents?: number;
  max_parallel_subagents?: number;
  avg_modular_files?: number;
  effective_tok_per_s?: number;

  avg_cost_usd?: number | null;
  total_cost_usd?: number | null;
  cost_source?: string;
  has_cost?: boolean;
  avg_energy_wh?: number | null;
  total_energy_wh?: number | null;
  avg_watts?: number;
  electricity_usd?: number;
  has_energy?: boolean;
  avg_input_tokens?: number;
  avg_output_tokens?: number;
  total_output_tokens?: number;
  visual_per_100wh?: number;
  visual_per_mtok?: number;
  subagent_completion_rate?: number;

  avg_fps?: number | null;
  p95_frame_ms?: number | null;
  is_realtime: boolean;
  avg_judge_score?: number | null;
  judge_model?: string;
  latest_run_id: string;
  has_video: boolean;
  recipe?: RecipeInfo | null;
}

export interface LeaderboardResponse {
  active_suite: string;
  suite_versions: string[];
  scoring_version?: string;
  provisional?: boolean;
  provisional_reason?: string;
  judge_models?: string[];
  badge_scope?: string;
  categories?: OutlierCategory[];
  pareto_frontier_configs?: OutlierCategoryWinner[];
  vote_cutoff_at?: string;
  attempt_selection?: string;
  exploratory?: boolean;
  real_control_votes?: number;
  real_control_rate?: number;
  task: string;
  mode?: "suite_index" | "tier_index" | "single_scene";
  scenes_total?: number;
  has_real_takes: boolean;
  total_runs: number;
  total_votes: number;
  total_reality_votes: number;
  rows: LeaderboardRow[];
}

export interface ArenaPairResponse {
  available: boolean;
  all_done?: boolean;
  reason?: string;
  pair_id?: string;
  suite_version?: string;
  task?: string;
  segment?: string;
  side_a?: { video_url: string };
  side_b?: { video_url: string };
  total_pairs?: number;
  judged_by_voter?: number;
  remaining?: number;
}

export interface ArenaVoteResponse {
  recorded: boolean;
  vote_id: string;
  outcome: string;
  fooled_a?: boolean;
  fooled_b?: boolean;
  is_real_a: boolean;
  is_real_b: boolean;
  reveal_a?: RunBundle | null;
  reveal_b?: RunBundle | null;
  real_take_a?: RealTake | null;
  real_take_b?: RealTake | null;
}

export const PROVIDER_COLORS: Record<string, string> = {
  Anthropic: "#c68b67",
  OpenAI: "#e2e8f0",
  Google: "#4ade80",
  DeepSeek: "#6366f1",
  Alibaba: "#fb923c",
  "Thinking Machines": "#a78bfa",
  Meta: "#60a5fa",
  xAI: "#c084fc",
  Mistral: "#f97316",
  Kimi: "#38bdf8",
  NVIDIA: "#84cc16",
  Local: "#2dd4bf",
  Reality: "#f59e0b",
  Other: "#94a3b8",
};

export function providerColor(provider?: string): string {
  if (!provider) return PROVIDER_COLORS.Other;
  return PROVIDER_COLORS[provider] || PROVIDER_COLORS.Other;
}

export const SCENE_LABELS: Record<string, { name: string; short: string }> = {
  "r-rain-window": { name: "Rainy Window", short: "Rain" },
  "r-glass-counter": { name: "Whiskey Glass", short: "Glass" },
  "r-wet-lot": { name: "Wet Parking Lot", short: "Lot" },
  "dusk-regatta": { name: "Sunset Sailboat", short: "Boat" },
  "last-call": { name: "Midnight Diner", short: "Diner" },
};

export function sceneFriendlyName(id?: string): string {
  if (!id) return "Scene";
  return SCENE_LABELS[id]?.name || id;
}

export function sceneFriendlyShort(id?: string, fallback?: string): string {
  if (id && SCENE_LABELS[id]) return SCENE_LABELS[id].short;
  return fallback || id || "";
}

export function friendlyModelName(model: string, effort?: string, recipeModel?: string): string {
  const declared = (recipeModel || "").trim();
  let m = (declared || model).trim();
  const slash = m.lastIndexOf("/");
  if (slash >= 0 && slash < m.length - 1) {
    m = m.slice(slash + 1);
  }
  // Strip redundant trailing effort only when not explicitly declared by recipe.model
  if (!declared && effort && m.toLowerCase().endsWith("-" + effort.toLowerCase())) {
    m = m.slice(0, -(effort.length + 1));
  }
  // Turn kebab-case slugs into readable Title Case (preserving GPT/Qwen/version numbers)
  const parts = m.split("-").filter(Boolean);
  const pretty = parts
    .map((p, i) => {
      const low = p.toLowerCase();
      if (low === "gpt") return "GPT";
      if (low === "a3b" || low === "a3") return p.toUpperCase();
      if (/^\d/.test(p) || /^\d+[bmk]$/i.test(p)) {
        // Join numeric version pieces cleanly (e.g. 5-5 -> 5.5 handled below)
        return p.toUpperCase();
      }
      if (i === 0 && low.startsWith("qwen")) return "Qwen" + p.slice(4);
      if (low === "deepseek") return "DeepSeek";
      return p.charAt(0).toUpperCase() + p.slice(1);
    })
    .join(" ")
    .replace(/\bGPT (\d)/g, "GPT-$1")
    .replace(/(\b\d)\s+(\d\b)/g, "$1.$2");

  if (effort) {
    return `${pretty} (${effort})`;
  }
  return pretty;
}

export function shortModelLabel(model: string, effort?: string, recipeModel?: string): string {
  return friendlyModelName(model, effort, recipeModel);
}

export function resolveEngineFilter(engineFilter: string, availableEngines: string[]): string {
  const needle = engineFilter.trim().toLowerCase();
  if (!needle) return "";
  return availableEngines.find((eng) => eng.trim().toLowerCase() === needle) ?? "";
}

export function formatTime(sec?: number | null): string {
  if (sec === undefined || sec === null || !Number.isFinite(sec) || sec <= 0) return "—";
  if (sec < 60) return `${Math.round(sec)}s`;
  const m = Math.round(sec / 60);
  if (m < 60) return `${m} min`;
  const h = Math.floor(m / 60);
  const rem = m % 60;
  return rem > 0 ? `${h}h ${rem}m` : `${h}h`;
}

export function formatMinutes(sec?: number | null): string {
  if (sec === undefined || sec === null || !Number.isFinite(sec) || sec <= 0) return "—";
  const mins = sec / 60;
  if (mins < 1) return "<1 min";
  if (mins < 10) return `${mins.toFixed(1)} min`;
  return `${Math.round(mins)} min`;
}

export function formatUSD(usd?: number | null): string {
  if (usd === undefined || usd === null || !Number.isFinite(usd) || usd <= 0) return "—";
  if (usd < 0.001) {
    return `$${usd.toFixed(6).replace(/0+$/, "").replace(/\.$/, "")}`;
  }
  if (usd < 0.01) {
    const trimmed = usd.toFixed(6).replace(/0+$/, "");
    const dec = trimmed.split(".")[1] || "";
    if (dec.length <= 3) return `$${usd.toFixed(3)}`;
    return `$${trimmed}`;
  }
  if (usd < 1) {
    const three = usd.toFixed(3);
    return three.endsWith("0") ? `$${usd.toFixed(2)}` : `$${three}`;
  }
  return `$${usd.toFixed(2)}`;
}

export function craftSourceLabel(src?: string): string {
  switch (src) {
    case "judge":
      return "judge prior";
    case "blended":
      return "blended";
    case "human_lower_bound":
      return "human lower bound";
    case "pending":
      return "pending judge";
    case "mixed":
      return "mixed";
    case "missing":
      return "missing";
    case "human":
      return "human";
    default:
      return "";
  }
}

export function formatBadgeLabel(badge: string): string {
  switch (badge) {
    case "overall":
      return "Overall";
    case "visual_craft":
      return "Visual Craft";
    case "value_40":
      return "Value ≥40";
    case "value_55":
      return "Value ≥55";
    case "value_75":
      return "Value ≥75";
    case "lowest_spend":
      return "Lowest Spend";
    case "lowest_spend_electricity":
      return "Lowest Elec";
    case "lowest_spend_billed":
      return "Lowest Billed";
    case "lowest_spend_hybrid":
      return "Lowest Hybrid";
    case "fastest_scene":
      return "Fastest Scene";
    case "fastest_suite":
      return "Fastest Suite";
    case "best_local":
      return "Best Local";
    case "best_open_weights":
      return "Best Open";
    case "pareto_frontier":
      return "Pareto";
    default:
      return badge;
  }
}

export function formatWh(wh?: number | null): string {
  if (wh === undefined || wh === null || !Number.isFinite(wh) || wh <= 0) return "—";
  if (wh >= 1000) return `${(wh / 1000).toFixed(2)} kWh`;
  if (wh >= 10) return `${Math.round(wh)} Wh`;
  return `${wh.toFixed(1)} Wh`;
}

export function formatTokens(n?: number): string {
  if (!n || !Number.isFinite(n) || n <= 0) return "—";
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`;
  if (n >= 1_000) return `${Math.round(n / 1_000)}k`;
  return `${Math.round(n)}`;
}

export const REALISM_TIERS = [
  { tier: 1, short: "Very Fake", desc: "Broken or cartoonish" },
  { tier: 2, short: "Video Game", desc: "Clearly computer-made" },
  { tier: 3, short: "Nice 3D", desc: "Good graphics, still 3D" },
  { tier: 4, short: "Almost Real", desc: "Had to look twice" },
  { tier: 5, short: "Looks Real!", desc: "Fooled me — looks filmed" },
] as const;

export function realismTierLabel(tier?: number): string {
  if (!tier || tier < 1 || tier > 5) return "—";
  const idx = Math.min(5, Math.max(1, Math.round(tier))) - 1;
  return REALISM_TIERS[idx].short;
}

export function buildAgentCopyText(r: RecipeInfo): string {
  const base = (r.agent_prompt || "").trim();
  const card = (r.recipe_card_url || "").trim();
  if (base) {
    if (card && !base.includes(card)) {
      return `${base}\n\nRecipe Card: ${card}`;
    }
    return base;
  }
  const parts = [`Reproduce inference recipe ${r.id || r.badge || r.engine || ""}`.trim()];
  if (card) parts.push(`Recipe Card: ${card}`);
  if (r.deploy_cmd) parts.push(`Deploy: ${r.deploy_cmd}`);
  return parts.join("\n");
}

export const ENGINE_COLORS: Record<string, string> = {
  Strata: "#f97316",
  SGLang: "#38bdf8",
  vLLM: "#4ade80",
  "llama.cpp": "#a78bfa",
  tqLLM: "#f472b6",
  MLX: "#2dd4bf",
  Ollama: "#eab308",
  Other: "#94a3b8",
};

const RECIPE_PALETTE = [
  "#f97316",
  "#38bdf8",
  "#4ade80",
  "#a78bfa",
  "#f472b6",
  "#2dd4bf",
  "#eab308",
  "#60a5fa",
];

export function engineGroupKey(row: LeaderboardRow): string {
  const eng = (row.recipe?.engine || "").trim();
  if (eng) return eng;
  return row.provider || "Other";
}

export function inferenceColor(row: LeaderboardRow, colorByStack: boolean, stackIdx = 0): string {
  if (!colorByStack) return providerColor(row.provider);
  const eng = (row.recipe?.engine || "").trim();
  if (eng) {
    for (const [k, v] of Object.entries(ENGINE_COLORS)) {
      if (k.toLowerCase() === eng.toLowerCase()) return v;
    }
  }
  return RECIPE_PALETTE[stackIdx % RECIPE_PALETTE.length];
}

export function inferenceShortTag(recipe?: RecipeInfo | null): string {
  if (!recipe) return "";
  const parts: string[] = [];
  if (recipe.engine) parts.push(recipe.engine);
  if (recipe.kv_quant) {
    const kv = recipe.kv_quant.toUpperCase();
    parts.push(kv.includes("KV") ? kv : `${kv} KV`);
  } else if (recipe.weights_quant) {
    parts.push(recipe.weights_quant);
  }
  if (parts.length > 0) return parts.join(" · ");
  if (recipe.badge) {
    return recipe.badge.length > 26 ? recipe.badge.slice(0, 25) + "…" : recipe.badge;
  }
  return recipe.id || "";
}

export function rowChartLabel(row: LeaderboardRow, compactModelForRecipe: boolean): string {
  const base = friendlyModelName(row.model, row.effort, row.recipe?.model);
  const stack = inferenceShortTag(row.recipe);
  if (!stack) return base;
  if (compactModelForRecipe) {
    const shortModel = shortModelLabel(row.model, undefined, row.recipe?.model);
    return `${shortModel} · ${stack}`;
  }
  return `${base} · ${stack}`;
}

export function formatContextSlots(ctx?: number, slots?: number): string {
  const ctxLabel = ctx && ctx > 0 ? `${Math.round(ctx / 1024)}K` : "";
  if (ctxLabel && slots && slots > 0) return `${slots}×${ctxLabel}`;
  return ctxLabel || (slots && slots > 0 ? `${slots} slots` : "—");
}

// localHardwareComparePerSceneUSD computes the client-side hardware-rate comparison cost per scene.
// For a verified shared batch device (suite_wall_verified), charge verified suite_wall_s / 5
// (amortized_s) instead of mean per-scene duration so a shared device is never double-charged.
export function localHardwareComparePerSceneUSD(
  isLocal: boolean | undefined,
  hwRateUSDPerHr: number,
  baseCostPerScene: number,
  avgWallS: number | null | undefined,
  suiteWallVerified: boolean | undefined,
  suiteWallS: number | undefined,
  amortizedS: number | undefined,
): number {
  if (!isLocal || hwRateUSDPerHr <= 0) return 0;
  const effectiveWallS =
    suiteWallVerified && ((amortizedS ?? 0) > 0 || (suiteWallS ?? 0) > 0)
      ? (amortizedS ?? 0) > 0
        ? amortizedS!
        : suiteWallS! / 5
      : avgWallS ?? 0;
  if (effectiveWallS <= 0) return 0;
  return baseCostPerScene + (effectiveWallS / 3600) * hwRateUSDPerHr;
}

// resolveEffectiveVoteCutoff returns the explicit prop/URL cutoff when present, or falls back to
// the first published snapshot cutoff pinned in UI state so toggling filters never silently drifts.
export function resolveEffectiveVoteCutoff(
  propCutoff: string | undefined,
  windowSearch: string,
  pinnedCutoff: string,
): string {
  const fromProp = (propCutoff || "").trim();
  if (fromProp) return fromProp;
  const fromURL = new URLSearchParams(windowSearch).get("vote_cutoff")?.trim() || "";
  if (fromURL) return fromURL;
  return (pinnedCutoff || "").trim();
}

// formatDetailRealityFooling formats the run detail fooling summary. When fooled_count is absent
// (such as legacy Suite 1.0 detail payloads), it renders only the rate and CI — never "0/1 fooled (100%)".
export function formatDetailRealityFooling(
  score: {
    fooled_count?: number | null;
    fooling_total?: number | null;
    fooling_rate: number;
    fooling_ci_low: number;
    fooling_ci_high: number;
    reality_votes: number;
  },
  mode: "human_rating" | "real_camera",
): string {
  const rate = `${score.fooling_rate.toFixed(0)}%`;
  const ci = `[${score.fooling_ci_low.toFixed(0)}–${score.fooling_ci_high.toFixed(0)}%]`;
  const hasCount = score.fooled_count !== undefined && score.fooled_count !== null;
  if (mode === "human_rating") {
    if (hasCount) {
      return `${score.fooled_count}/${score.fooling_total ?? score.reality_votes} fooled (${rate} ${ci})`;
    }
    return `${rate} fooled ${ci} (${score.reality_votes} checks)`;
  }
  if (hasCount) {
    return `${score.fooled_count}/${score.fooling_total ?? score.reality_votes} · ${rate} ${ci} (${score.reality_votes} checks)`;
  }
  return `${rate} ${ci} (${score.reality_votes} checks)`;
}
