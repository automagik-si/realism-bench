// The numbers that "How it works" explains. They repeat internal/server/scoring_v22.go and
// internal/eval/policy.go, and a test compares them.
export const RULES = {
  frameRatePoints: 300,
  realTimePoints: 100,
  fullFrameRate: 60,
  speedFullS: 180,
  speedNoneS: 7200,
  costFullUSD: 0.0001,
  costNoneUSD: 10,
  electricityUSDPerKWh: 0.15,
  /** The judge's score weighs as much as the ratings of this many verified people. */
  judgeWeight: 8,
  three: "0.187.0",
  filmQuality: 16,
  tilePx: 40,
  pathTolerance: "1 mm and 0.05 degrees",
  realTimeFPS: 30,
  realTimeSlowMs: 50,
  stallMs: 83.3,
  stalls: 1,
};

/** Points between full and none run on a logarithm, so each doubling or tenfold step is worth the same. */
export function pointsPerStep(max: number, full: number, none: number, step: number): number {
  return Math.round((max * Math.log(step)) / Math.log(none / full));
}

/** What each part of a score needs for all of its points, and what earns none. */
export const EARNING: Record<string, { full: string; none: string; between?: string }> = {
  craft: { full: "100 of 100 from the judging", none: "0 of 100" },
  gate: { full: "Every check passed", none: "One check failed. The whole scene then gets no points" },
  efficiency: {
    full: "$0.0001 or less for a scene, for the API or the electricity",
    none: "$10 or more, or no usable cost",
    between: `Ten times cheaper is worth ${pointsPerStep(800, RULES.costFullUSD, RULES.costNoneUSD, 10)} points`,
  },
  speed: {
    full: "3 minutes or less to build a scene",
    none: "2 hours or more, or no recorded time",
    between: `Twice as fast is worth ${pointsPerStep(600, RULES.speedFullS, RULES.speedNoneS, 2)} points`,
  },
  perf: {
    full: "60 frames a second (300 points) and no stutter (100 points)",
    none: "It was not measured on a real graphics card",
  },
  turing: {
    full: "Half of the verified raters, and four more, take it for a real film",
    none: "No verified rater does, or there are no verified ratings",
  },
};
