import { useEffect, useState } from "react";

const WIDTHS = [320, 640, 1280];

export function frameSources(src: string): { src: string; srcSet: string } {
  return { src: `${src}?w=640`, srcSet: WIDTHS.map((w) => `${src}?w=${w} ${w}w`).join(", ") };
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
  const [failed, setFailed] = useState("");
  useEffect(() => setFailed(""), [src]);
  if (!src || failed === src) return <span className="frame frame-missing">{missing}</span>;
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
        setFailed(src);
        onMissing?.();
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
