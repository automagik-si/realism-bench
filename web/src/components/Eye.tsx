interface Props {
  /** For each model on the site: is it still in the running for the visitor's first place? */
  spokes: boolean[];
  /** 0 to 1. */
  focus: number;
  size: number;
}

/** "Your eye": one spoke for each model, bright while it is in the running, and a pupil that opens as the votes settle. */
export function Eye({ spokes, focus, size }: Props) {
  const n = Math.max(spokes.length, 1);
  const width = Math.min(6.5, ((2 * Math.PI * 38) / n) * 0.5);
  return (
    <svg className="eye" viewBox="0 0 100 100" width={size} height={size} aria-hidden="true">
      {spokes.map((lit, i) => (
        <line key={i} className={lit ? "lit" : ""} x1="50" y1="4" x2="50" y2="22" strokeWidth={width} transform={`rotate(${(i * 360) / n} 50 50)`} />
      ))}
      <circle className="eye-pupil" cx="50" cy="50" r="20" style={{ transform: `scale(${0.35 + 0.65 * focus})` }} />
    </svg>
  );
}
