import { useEffect, useState } from "react";

const WIDTHS = [320, 640, 1280];

export function frameSources(src: string): { src: string; srcSet: string } {
  return { src: `${src}?w=640`, srcSet: WIDTHS.map((w) => `${src}?w=${w} ${w}w`).join(", ") };
}

/** The waits before a picture is asked for again. The server says "come back later" when too many are being made. */
const RETRY_MS = [1500, 4000, 9000];

/** How long to wait after so many failures, or null once it is time to give up. The spread keeps a crowd apart. */
export function retryDelay(failures: number, spread = Math.random()): number | null {
  const ms = RETRY_MS[failures - 1];
  return ms === undefined ? null : Math.round(ms * (1 + spread / 2));
}

interface Props {
  src: string;
  alt: string;
  /** How wide the picture is shown, in the syntax of the img sizes attribute. */
  sizes: string;
  eager?: boolean;
  missing?: string;
  onMissing?: () => void;
}

/** A still of a film. It always takes the space of a 16:9 picture, also before it has loaded. */
export function Frame({ src, alt, sizes, eager, missing = "No picture", onMissing }: Props) {
  const [trouble, setTrouble] = useState({ src: "", failures: 0, wait: 0 as number | null });
  const { failures, wait } = trouble.src === src ? trouble : { failures: 0, wait: 0 };
  useEffect(() => {
    if (!wait) return;
    const timer = window.setTimeout(() => setTrouble({ src, failures, wait: 0 }), wait);
    return () => window.clearTimeout(timer);
  }, [src, failures, wait]);
  if (!src || wait === null) return <span className="frame frame-missing">{missing}</span>;
  if (wait) return <span className="frame" role="img" aria-label={alt} />;
  return (
    <img
      className="frame"
      {...frameSources(src)}
      sizes={sizes}
      alt={alt}
      width={1920}
      height={1080}
      loading={eager ? "eager" : "lazy"}
      decoding="async"
      onError={() => {
        const next = retryDelay(failures + 1);
        setTrouble({ src, failures: failures + 1, wait: next });
        if (next === null) onMissing?.();
      }}
    />
  );
}

/** Loads the pictures first, so that all of them can change at the same instant. */
export async function preloadFrames(srcs: string[], sizes: string, limitMs = 2500): Promise<void> {
  const all = srcs.filter(Boolean).map((src) => {
    const img = new Image();
    img.sizes = sizes;
    img.srcset = frameSources(src).srcSet;
    return img.decode().catch(() => {});
  });
  await Promise.race([Promise.all(all), new Promise((done) => window.setTimeout(done, limitMs))]);
}
