// The card at the end of a round, as a picture and as a link. Neither holds an ID or a vote.
import { frameAt } from "./scenes.ts";

export interface CardFacts {
  title: string;
  /** The first models, at most three. */
  names: string[];
  line: string;
  /** For each model on the site: is it still in the running? */
  spokes: boolean[];
  focus: number;
  picture?: string;
}

const W = 1080;
const H = 1350;

/** The link opens the voting page. What stands behind the # never reaches a server. */
export function cardLink(ids: string[], origin = window.location.origin): string {
  return `${origin}/vote#top=${ids.slice(0, 3).map(encodeURIComponent).join(",")}`;
}

/** The models of a shared link. Only models of this site count, so nobody can write a text of their own into it. */
export function readCard(hash: string, known: string[]): string[] {
  const list = /^#top=([^&]*)$/.exec(hash)?.[1] ?? "";
  const ids = list.split(",").map((x) => {
    try {
      return decodeURIComponent(x);
    } catch {
      return "";
    }
  });
  return [...new Set(ids)].filter((id) => known.includes(id)).slice(0, 3);
}

/** The eye: one spoke for each model, bright while it is in the running. */
export function drawEye(c: CanvasRenderingContext2D, x: number, y: number, r: number, spokes: boolean[], focus: number, on: string, off: string) {
  const step = (Math.PI * 2) / Math.max(spokes.length, 1);
  c.lineCap = "round";
  c.lineWidth = Math.min(r * 0.13, r * step * 0.45);
  spokes.forEach((lit, i) => {
    const a = i * step - Math.PI / 2;
    c.strokeStyle = lit ? on : off;
    c.beginPath();
    c.moveTo(x + Math.cos(a) * r * 0.58, y + Math.sin(a) * r * 0.58);
    c.lineTo(x + Math.cos(a) * r * 0.94, y + Math.sin(a) * r * 0.94);
    c.stroke();
  });
  c.fillStyle = on;
  c.beginPath();
  c.arc(x, y, r * (0.14 + 0.26 * focus), 0, Math.PI * 2);
  c.fill();
}

function picture(url: string): Promise<HTMLImageElement | null> {
  return new Promise((done) => {
    const img = new Image();
    img.crossOrigin = "anonymous";
    img.onload = () => done(img);
    img.onerror = () => done(null);
    img.src = url;
    setTimeout(() => done(null), 6000);
  });
}

/** Breaks a text into lines that fit. */
function lines(c: CanvasRenderingContext2D, text: string, width: number): string[] {
  const out: string[] = [];
  let line = "";
  for (const word of text.split(" ")) {
    const longer = line ? `${line} ${word}` : word;
    if (line && c.measureText(longer).width > width) {
      out.push(line);
      line = word;
    } else line = longer;
  }
  return [...out, line];
}

export async function drawCard(f: CardFacts): Promise<Blob | null> {
  const canvas = document.createElement("canvas");
  canvas.width = W;
  canvas.height = H;
  const c = canvas.getContext("2d");
  if (!c) return null;
  const [img] = await Promise.all([f.picture ? picture(f.picture) : null, document.fonts?.load("500 80px Fredoka"), document.fonts?.load("400 40px 'DM Sans'")]);
  c.fillStyle = "#100f12";
  c.fillRect(0, 0, W, H);
  if (img) {
    const h = (W * 9) / 16;
    c.drawImage(img, 0, 0, W, h);
    const fade = c.createLinearGradient(0, h * 0.45, 0, h + 2);
    fade.addColorStop(0, "rgba(16,15,18,0)");
    fade.addColorStop(1, "#100f12");
    c.fillStyle = fade;
    c.fillRect(0, 0, W, h + 2);
  }
  drawEye(c, W - 190, 540, 112, f.spokes, f.focus, "#7fd8ea", "rgba(243,233,221,0.18)");
  c.fillStyle = "#b3aba3";
  c.font = "400 40px 'DM Sans', sans-serif";
  c.fillText(f.title, 72, 640);
  let y = 760;
  f.names.forEach((name, i) => {
    let size = i ? 58 : 92;
    do c.font = `500 ${size}px Fredoka, 'DM Sans', sans-serif`;
    while (c.measureText(name).width > W - 230 && (size -= 4) > 28);
    c.fillStyle = i ? "#f3e9dd" : "#7fd8ea";
    c.fillText(String(i + 1), 72, y);
    c.fillStyle = "#f3e9dd";
    c.fillText(name, 158, y);
    y += i ? 88 : 108;
  });
  c.font = "400 38px 'DM Sans', sans-serif";
  c.fillStyle = "#b3aba3";
  for (const l of lines(c, f.line, W - 144)) c.fillText(l, 72, (y += 54) - 30);
  c.fillStyle = "#f3e9dd";
  c.font = "500 42px Fredoka, 'DM Sans', sans-serif";
  c.fillText("Realism Mark", 72, H - 76);
  c.font = "400 36px 'DM Sans', sans-serif";
  c.fillStyle = "#b3aba3";
  c.textAlign = "right";
  c.fillText(`${window.location.host}/vote`, W - 72, H - 76);
  // A picture from another address can make the canvas unreadable.
  try {
    return await new Promise((done) => canvas.toBlob(done, "image/png"));
  } catch {
    return img ? drawCard({ ...f, picture: undefined }) : null;
  }
}

/** The middle frame of a film, small enough for the card. */
export function cardPicture(shot?: string): string | undefined {
  return shot ? `${frameAt(shot, 1)}?w=1280` : undefined;
}
