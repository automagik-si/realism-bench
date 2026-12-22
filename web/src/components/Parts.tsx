import { useEffect, useState } from "react";
import { points, type Part } from "../plain.ts";
import { WRONG_CHIP, WRONG_CHIP_ENERGY } from "../power.ts";

/** What a score is made of. The bars share one scale, so their lengths can be compared. */
export function Parts({ parts, total, of = 10000 }: { parts: Part[]; total: number | null; of?: number }) {
  const widest = Math.max(...parts.map((p) => p.max));
  return (
    <table className="parts">
      <caption className="sr">Where the points come from</caption>
      <tbody>
        {parts.map((p) => (
          <tr key={p.key}>
            <th scope="row">
              {p.label}
              <span>{p.note}</span>
            </th>
            <td className="parts-bar" aria-hidden="true">
              <span style={{ width: `${(p.max / widest) * 100}%` }}>
                <i style={{ width: `${p.max ? ((p.value ?? 0) / p.max) * 100 : 0}%` }} />
              </span>
            </td>
            <td className="num">
              {points(p.value)}
              {p.value !== null && <span> of {points(p.max)}</span>}
            </td>
          </tr>
        ))}
      </tbody>
      <tfoot>
        <tr>
          <th scope="row">Score</th>
          <td aria-hidden="true" />
          <td className="num">
            {points(total)}
            {typeof total === "number" && <span> of {points(of)}</span>}
          </td>
        </tr>
      </tfoot>
    </table>
  );
}

/** A list of names and values. Rows without a value are left out. */
export function Facts({ items }: { items: [string, React.ReactNode][] }) {
  return (
    <dl className="facts">
      {items
        .filter(([, v]) => v !== "" && v !== null && v !== undefined && v !== false)
        .map(([k, v]) => (
          <div key={k}>
            <dt>{k}</dt>
            <dd>{v}</dd>
          </div>
        ))}
    </dl>
  );
}

/** A cost or a reading that is known to be too low, with the reason on request. */
export function TooLow({ children, energy = false }: { children: React.ReactNode; energy?: boolean }) {
  return (
    <details className="too-low">
      <summary>{children}</summary>
      <p>{energy ? WRONG_CHIP_ENERGY : WRONG_CHIP}</p>
    </details>
  );
}

export function CopyButton({ text, label }: { text: string; label: string }) {
  const [said, setSaid] = useState("");
  useEffect(() => {
    if (!said) return;
    const timer = window.setTimeout(() => setSaid(""), 2000);
    return () => window.clearTimeout(timer);
  }, [said]);
  return (
    <button
      type="button"
      className="button quiet"
      onClick={() => {
        if (!navigator.clipboard) setSaid("Copying is blocked");
        else navigator.clipboard.writeText(text).then(() => setSaid("Copied"), () => setSaid("Copying is blocked"));
      }}
    >
      <span aria-live="polite">{said || label}</span>
    </button>
  );
}
