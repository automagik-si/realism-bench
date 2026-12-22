import type { EvalReport, LeaderboardRow, SceneScore } from "./types";

export interface Scene {
  id: string;
  name: string;
  short: string;
  /** Length of the film, in seconds. */
  length: number;
  /** The seconds at which the evaluator stores a frame of every run, in order: cp_0, cp_1, ... */
  stops: number[];
}

// The same values as tasks/<id>/task.json. A test compares them.
export const SCENES: Scene[] = [
  { id: "r-wet-lot", name: "Wet parking lot", short: "Lot", length: 10, stops: [2, 5, 8] },
  { id: "r-glass-counter", name: "Whiskey glass", short: "Glass", length: 10, stops: [2, 5, 8] },
  { id: "r-rain-window", name: "Rainy window", short: "Rain", length: 10, stops: [2, 5, 8] },
  { id: "dusk-regatta", name: "Sunset sailboat", short: "Boat", length: 16, stops: [2, 8, 14] },
  { id: "last-call", name: "Midnight diner", short: "Diner", length: 45, stops: [5, 20, 35, 42] },
];

export function findScene(id?: string | null): Scene | undefined {
  return SCENES.find((s) => s.id === id);
}

export function sceneName(id?: string): string {
  return findScene(id)?.name ?? id ?? "Scene";
}

export function middleStop(scene: Scene): number {
  return Math.floor(scene.stops.length / 2);
}

export function timecode(seconds: number): string {
  return `${Math.floor(seconds / 60)}:${String(Math.floor(seconds % 60)).padStart(2, "0")}`;
}

/**
 * The frame a run shows at one of the scene's stops. The API names one frame per scene, and the
 * others sit beside it under the same name with another number.
 */
export function frameAt(shot: string | undefined, stop: number): string {
  return shot ? shot.replace(/\/cp_\d+\.png$/, `/cp_${stop}.png`) : "";
}

export function sceneOf(row: LeaderboardRow, sceneID: string): SceneScore | undefined {
  return row.scene_scores?.find((s) => s.id === sceneID);
}

/** What a scene must pass, in plain words. Where only some scenes have a check, the third text says which. */
export const CHECKS: [keyof EvalReport, string, string?][] = [
  ["zero_asset_ok", "Uses no photos, models or fonts from outside"],
  ["rail_ok", "Follows the set camera path"],
  ["determinism_ok", "Draws the same picture every time"],
  ["reload_ok", "Looks the same after a reload"],
  ["seed_sensitive_ok", "Changes when the random seed changes"],
  ["parity_ok", "Plays live as it was filmed"],
  ["counterfactual_ok", "The picture changes when a letter of the neon sign goes dark", "In the four scenes with a neon sign, the picture changes when one of its letters goes dark"],
  ["motion_ok", "Moves, and is not a still picture"],
  ["offrail_ok", "Is solid 3D from other angles"],
];

/** Where the camera goes besides its path, to see whether the scene is solid. */
export const ANGLES: [string, string][] = [["left", "From the left"], ["right", "From the right"], ["high", "From above"], ["reverse", "From behind"]];

/** One of those views, beside a frame of the film: /screenshots/cp_1.png has /offrail/cp_1_left.png. */
export function angleOf(shot: string | undefined, angle: string): string {
  return shot && /\/screenshots\/cp_\d+\.png$/.test(shot) ? shot.replace(/\/screenshots\/(cp_\d+)\.png$/, `/offrail/$1_${angle}.png`) : "";
}
