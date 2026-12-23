// The wall's player, with films that a test can stall, delay and refuse. The film is that of together.test.mjs.
import test, { afterEach, beforeEach, mock } from "node:test";
import assert from "node:assert/strict";
import { playWall } from "../src/wallPlayer.ts";

const STEP = 10;
let films = [];

class Film extends EventTarget {
  paused = true;
  seeking = false;
  ended = false;
  error = null;
  playbackRate = 1;
  loop = true;
  /** 0: no address. The browser keeps the last currentSrc even then. */
  networkState = 2;
  currentSrc = "the film before";
  duration = 10;
  /** How far the film is loaded, in seconds. */
  data = 0;
  /** The browser never promises to play through. */
  modest = false;
  /** ms from play() to the first new frame, ms for a seek, and how fast its clock runs. */
  lag = 0;
  seekMs = 30;
  speed = 1;
  refuse = false;
  /** Frames per second to which a seek snaps, as in Safari and Firefox (0: it lands exactly), and the time of the first frame. */
  snap = 0;
  first = 0;
  seeks = 0;
  #at = 0;
  #from = 0;
  #seekEnd = 0;
  #state = 0;
  constructor(has = {}) {
    super();
    Object.assign(this, has);
    films.push(this);
  }
  say(name) {
    this.dispatchEvent(new Event(name));
  }
  getAttribute() {
    return this.networkState ? "x" : null;
  }
  get readyState() {
    if (this.data <= 0) return 0;
    if (this.seeking) return 1;
    if (this.data >= this.duration) return this.modest ? 3 : 4;
    return this.data - this.#at > 3 && !this.modest ? 4 : this.data - this.#at > 0.1 ? 3 : 2;
  }
  get currentTime() {
    return this.#at;
  }
  set currentTime(t) {
    this.seeks++;
    if (this.snap) t = Math.max(this.first, this.first + Math.round((t - this.first) * this.snap) / this.snap);
    this.#at = Math.min(t, this.duration);
    this.ended = false;
    this.seeking = true;
    this.#seekEnd = Date.now() + (typeof this.seekMs === "function" ? this.seekMs() : this.seekMs);
  }
  play() {
    if (this.refuse) return Promise.reject(Object.assign(new Error("no"), { name: "NotAllowedError" }));
    if (this.ended) this.currentTime = 0;
    this.paused = false;
    this.#from = Date.now() + this.lag;
    return Promise.resolve();
  }
  pause() {
    if (this.paused) return;
    this.paused = true;
    queueMicrotask(() => this.say("pause"));
  }
  step() {
    if (this.seeking && Date.now() >= this.#seekEnd) {
      this.seeking = false;
      this.say("seeked");
    }
    const ready = this.readyState;
    if (ready !== this.#state) {
      const was = this.#state;
      this.#state = ready;
      if (ready > was) this.say(ready === 4 ? "canplaythrough" : ready === 3 ? "canplay" : "loadeddata");
      else if (ready < 3 && !this.paused && !this.seeking) this.say("waiting");
    }
    if (this.paused || this.seeking || this.ended || ready < 3 || Date.now() < this.#from) return;
    this.#at = Math.min(this.duration, this.#at + (STEP / 1000) * this.playbackRate * this.speed);
    if (this.#at >= this.duration) {
      this.ended = this.paused = true;
      this.say("pause");
      this.say("ended");
    }
  }
}

const FRAME = 1 / 30;
const STEP_IN = 0.1; // closer than this to the clock is in step
const flush = async () => {
  for (let i = 0; i < 6; i++) await Promise.resolve();
};
async function run(ms, each = () => {}) {
  for (let t = 0; t < ms; t += STEP) {
    mock.timers.tick(STEP);
    films.forEach((f) => f.step());
    await flush();
    each();
  }
}
const spread = (list) => Math.max(...list.map((f) => f.currentTime)) - Math.min(...list.map((f) => f.currentTime));
const full = (has) => new Film({ data: 1000, ...has });

let page;
let walls = [];
let covered = false;
function wall(list, options) {
  const s = playWall({ autoplay: true, covered: () => covered, onChange: (x) => s.states.push(x), ...options });
  s.states = [];
  s.told = [];
  s.enter = (f) => s.add(f, () => s.told.push(films.indexOf(f)), () => s.told.push(`gone ${films.indexOf(f)}`));
  list.forEach(s.enter);
  walls.push(s);
  return s;
}
beforeEach(() => {
  mock.timers.enable({ apis: ["setInterval", "setTimeout", "Date"], now: 1_000_000 });
  films = [];
  covered = false;
  page = globalThis.document = Object.assign(new EventTarget(), { hidden: false });
});
afterEach(() => {
  walls.forEach((s) => s.stop());
  walls = [];
  delete globalThis.document;
  mock.timers.reset();
});
function setHidden(yes) {
  page.hidden = yes;
  page.dispatchEvent(new Event("visibilitychange"));
}

test("the others start without a slow film, and it joins them in step", async () => {
  const [a, b, c] = [full(), full(), new Film()];
  const s = wall([a, b, c]);
  await run(1400);
  assert.deepEqual([a.paused, s.state], [true, "loading"], "they give it a moment");
  await run(400);
  assert.deepEqual([a.paused, b.paused, c.paused, s.state], [false, false, true, "playing"]);
  assert.deepEqual(s.told, [0, 1]);
  c.data = 10;
  await run(3000);
  assert.deepEqual([c.paused, s.told], [false, [0, 1, 2]]);
  assert.ok(spread([a, b, c]) < FRAME, `${spread([a, b, c])} s apart`);
  assert.equal(a.seeks, 0, "the others did not stop for it");
});

test("a film that runs dry comes back, and the others go on", async () => {
  const [a, b, c] = [full(), full(), new Film({ data: 4 })];
  wall([a, b, c]);
  await run(4500);
  const at = a.currentTime;
  await run(1000);
  assert.ok(a.currentTime - at > 0.98, "at full speed");
  c.data = 10;
  await run(3000);
  assert.equal(c.paused, false);
  assert.ok(spread([a, b, c]) < FRAME);
});

test("the clock stands only when every film is dry", async () => {
  const [a, b] = [new Film({ data: 3 }), new Film({ data: 3 })];
  const s = wall([a, b]);
  await run(6000);
  assert.equal(s.state, "waiting");
  assert.ok(s.at < 3);
  a.data = b.data = 10;
  await run(1000);
  assert.equal(s.state, "playing");
  assert.ok(spread([a, b]) < FRAME);
});

test("a film that leads and runs dry does not keep those that have data", async () => {
  const [a, b] = [new Film({ data: 3 }), new Film()];
  const s = wall([a, b]);
  await run(2500);
  b.data = 10;
  await run(3000);
  assert.deepEqual([b.paused, s.state], [false, "playing"]);
  assert.ok(b.currentTime > 3);
});

test("films come into view and leave it while the others play", async () => {
  const [a, b] = [full(), full()];
  const s = wall([a, b]);
  await run(2000);
  const c = full();
  s.enter(c);
  s.remove(a);
  await run(1500);
  assert.deepEqual([a.paused, b.paused, c.paused], [true, false, false]);
  assert.ok(spread([b, c]) < FRAME);
  // A quick scroll replaces all of them. The new ones go on from the same second.
  const at = b.currentTime;
  s.remove(b);
  s.remove(c);
  const d = full();
  s.enter(d);
  await run(500);
  assert.equal(d.paused, false);
  assert.ok(d.currentTime >= at && d.currentTime < at + 0.6, `${d.currentTime}, was ${at}`);
});

test("a broken film leaves, a jump takes all along, and the last one that breaks ends it until one more comes", async () => {
  const [a, b, c] = [full(), full(), new Film()];
  const s = wall([a, b, c]);
  const breaks = (f) => ((f.error = {}), f.say("error"));
  await run(300);
  breaks(c);
  await run(300);
  assert.deepEqual([s.told, s.state], [["gone 2", 0, 1], "playing"]);
  s.seek(8);
  await run(500);
  assert.ok(a.currentTime > 8 && spread([a, b]) < FRAME);
  await run(3000);
  assert.ok(a.currentTime < 3 && !a.paused && spread([a, b]) < FRAME, "it loops together");
  breaks(a);
  breaks(b);
  assert.deepEqual([s.told.slice(3), s.state], [["gone 0", "gone 1"], "failed"]);
  const d = full();
  s.enter(d);
  await run(1000);
  assert.deepEqual([d.paused, s.state], [false, "playing"], "another chance");
});

test("a refused start asks for a tap, and a film that came after the tap waits for the next one", async () => {
  const [a, b] = [full({ refuse: true }), full({ refuse: true })];
  const s = wall([a, b]);
  await run(500);
  assert.equal(s.state, "blocked");
  a.refuse = b.refuse = false;
  s.play();
  await run(500);
  assert.equal(s.state, "playing");
  const c = full({ refuse: true });
  s.enter(c);
  await run(1500);
  assert.deepEqual([a.paused, b.paused, c.paused, s.state], [false, false, true, "playing"]);
  assert.ok(!s.told.includes("gone 2"), "it is not broken");
  c.refuse = false;
  page.dispatchEvent(new Event("click"));
  await run(2000);
  assert.equal(c.paused, false);
  assert.ok(spread([a, b, c]) < FRAME);
  // If the browser refuses all of them, the button asks again.
  a.refuse = b.refuse = c.refuse = true;
  s.seek(1);
  await run(500);
  assert.equal(s.state, "blocked");
});

test("when only refused films are left, the button asks for a tap, and one tap plays them", async () => {
  for (const how of ["remove", "error"]) {
    const a = full();
    const s = wall([a]);
    await run(500);
    const [b, c] = [full({ refuse: true }), full({ refuse: true })];
    s.enter(b);
    s.enter(c);
    await run(1500);
    assert.deepEqual([a.paused, s.state], [false, "playing"]);
    if (how === "remove") s.remove(a);
    else (a.error = {}), a.say("error");
    await run(1000);
    assert.equal(s.state, "blocked", how);
    b.refuse = c.refuse = false;
    s.play();
    await run(1000);
    assert.deepEqual([b.paused, c.paused, s.state], [false, false, "playing"], how);
    assert.ok(spread([b, c]) < FRAME);
    s.stop();
  }
  // A scroll that takes the last one that plays and brings one that can play asks for nothing.
  const [a, b, c] = [full(), full({ refuse: true }), full()];
  const s = wall([a]);
  await run(500);
  s.enter(b);
  await run(1500);
  s.remove(a);
  s.enter(c);
  await run(1000);
  assert.deepEqual([c.paused, s.state, s.states.includes("blocked")], [false, "playing", false]);
  // And without any film there is nothing to ask for.
  s.remove(b);
  s.remove(c);
  await run(1000);
  assert.equal(s.state, "ready");
});

test("a film that never sends anything is given up after 15 seconds, but one that sends a little is not", async () => {
  const [a, b, c] = [full(), new Film(), new Film()];
  const s = wall([a, b, c]);
  let n = 0;
  await run(40_000, () => ++n % 1000 === 0 && c.say("progress"));
  assert.deepEqual([a.paused, s.state, s.told], [false, "playing", [0, "gone 1"]]);
});

/** An iPhone's film: it loads only after play(). */
class Idle extends Film {
  networkState = 1;
  play() {
    if (!this.data) setTimeout(() => (this.data = 10), 200);
    return super.play();
  }
}

test("a phone that loads only after play() is asked soon, also for films that come later", async () => {
  const [a, b] = [new Idle(), new Idle()];
  const s = wall([a, b]);
  await run(1000);
  assert.equal(s.state, "playing");
  const c = new Idle();
  s.enter(c);
  await run(3000);
  assert.deepEqual([c.paused, s.told], [false, [0, 1, 2]]);
  assert.ok(spread([a, b, c]) < FRAME);
});

test("a film that is too slow for the device holds up nobody and is not given up", async () => {
  const [a, b, c] = [full({ duration: 100 }), full({ duration: 100 }), full({ duration: 100, speed: 0.3 })];
  const s = wall([a, b, c]);
  await run(40_000);
  assert.deepEqual([a.paused, b.paused, s.told, s.state], [false, false, [0, 1, 2], "playing"]);
  assert.ok(a.currentTime > 39);
});

test("when the system pauses one film, all of them pause", async () => {
  const [a, b] = [full(), full()];
  const s = wall([a, b]);
  await run(1000);
  a.pause();
  await run(200);
  assert.deepEqual([b.paused, s.state], [true, "paused"]);
});

// From the review of the first version: each of these stood still, was given up or began at 0:00.
test("ten minutes of a 10-second scene: nobody is given up, and nobody stands still", async () => {
  const has = [{}, { seekMs: 50 }, { seekMs: 300 }, { seekMs: 450 }, { seekMs: 900 }, { modest: true }, { modest: true, seekMs: 450 }, { duration: 9.97 }, { lag: 250 }, { snap: 30, first: 0.02 }];
  const list = has.map((h) => full(h));
  const s = wall(list);
  const still = list.map(() => ({ at: 0, since: Date.now(), most: 0 }));
  await run(600_000, () =>
    list.forEach((f, i) => {
      const k = still[i];
      if (f.currentTime !== k.at && !f.seeking) (k.at = f.currentTime), (k.since = Date.now());
      k.most = Math.max(k.most, Date.now() - k.since);
    }),
  );
  assert.deepEqual(s.told.filter((x) => typeof x === "string"), [], "nobody was given up");
  still.forEach((k, i) => assert.ok(k.most < 2000, `film ${i} stood still for ${k.most} ms`));
  assert.ok(list.every((f) => !f.paused));
});

test("a film on its way ahead turns back with the others at a jump and at the loop", async () => {
  for (const [from, jump] of [[40, 5], [44, null]]) {
    const [a, b, c] = [full({ duration: 45 }), full({ duration: 45 }), full({ duration: 45, seekMs: 800 })];
    const s = wall([a, b]);
    s.seek(from);
    await run(300);
    s.enter(c);
    await run(200);
    if (jump) s.seek(jump);
    await run(4000);
    assert.equal(c.paused, false);
    assert.ok(a.currentTime < 10 && spread([a, b, c]) < STEP_IN, `${a.currentTime} and ${c.currentTime}`);
    s.stop();
  }
});

test("pause, scroll to other films, play: they go on where the clock was", async () => {
  const [a, b] = [full({ duration: 45 }), full({ duration: 45 })];
  const s = wall([a, b]);
  s.seek(20);
  await run(2300);
  s.pause();
  const at = s.at;
  assert.ok(at > 22);
  s.remove(a);
  s.remove(b);
  const [c, d] = [full({ duration: 45 }), full({ duration: 45 })];
  await run(500);
  s.enter(c);
  s.enter(d);
  await run(1000);
  assert.deepEqual([c.paused, s.state], [true, "paused"]);
  s.play();
  await run(500);
  assert.ok(!c.paused && c.currentTime >= at && c.currentTime < at + 0.6, `${c.currentTime}, was ${at}`);
  assert.ok(spread([c, d]) < FRAME);
});

test("without films no timer runs and nothing is said to load", async () => {
  const a = full();
  const s = wall([]);
  assert.equal(s.state, "ready");
  s.enter(a);
  await run(1000);
  s.remove(a);
  assert.equal(s.state, "ready");
  let asked = 0;
  covered = false;
  const quiet = wall([], { covered: () => (asked++, false) });
  await run(1000);
  assert.deepEqual([asked, quiet.state], [0, "ready"]);
});

test("whatever a visitor does, a few seconds later every film with data plays in step", async () => {
  let seed = 7;
  const random = (n) => ((seed = (seed * 1103515245 + 12345) % 2147483648) >> 8) % n;
  for (let round = 0; round < 60; round++) {
    films = [];
    covered = page.hidden = false;
    const duration = [10, 16, 45][random(3)];
    const make = () => full({ duration, seekMs: () => 30 + random(870), lag: random(150), modest: random(3) === 0, snap: random(2) * 30, data: random(6) ? 1000 : random(5) });
    let on = [make(), make(), make(), make()];
    const s = wall(on);
    let wanted = true;
    const did = [];
    const acts = {
      seek: () => s.seek(random(duration)),
      end: () => s.seek(duration - 1),
      scroll: () => {
        for (let n = 1 + random(4); n; n--) s.remove(on.shift()), on.push(make()), s.enter(on.at(-1));
      },
      pause: () => (s.pause(), (wanted = false)),
      play: () => (s.play(), (wanted = true)),
      hide: () => setHidden(!page.hidden),
      cover: () => ((covered = !covered), s.look()),
      dry: () => (on[random(4)].data = random(8)),
      wait: () => {},
    };
    for (let n = 0; n < 12; n++) {
      const name = Object.keys(acts)[random(9)];
      did.push(name);
      acts[name]();
      await run([20, 300, 1500, 4000][random(4)]);
    }
    if (page.hidden) setHidden(false);
    covered = false;
    if (!wanted) s.play();
    await run(6000);
    // Not in the moment of the loop, when all are on their way back to the start.
    for (let n = 0; n < 40 && (s.at < 3 || s.at > duration - 1); n++) await run(250);
    const fed = on.filter((f) => f.data === 1000);
    const story = `round ${round}, ${did.join(" ")}: ${on.map((f) => `${f.currentTime.toFixed(2)}${f.paused ? " paused" : ""} data ${f.data}`)} at ${s.at.toFixed(2)}`;
    assert.ok(fed.every((f) => !f.paused && Math.abs(f.currentTime - s.at) < STEP_IN), story);
    assert.ok(!s.told.some((x) => typeof x === "string" && films[+x.slice(5)].data === 1000), story);
    s.stop();
  }
});
