// The rules by which films play as one, with films that a test can stall, delay and refuse.
import test, { afterEach, beforeEach, mock } from "node:test";
import assert from "node:assert/strict";
import { playTogether } from "../src/together.ts";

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
    if (this.data >= this.duration) return 4;
    return this.data - this.#at > 3 ? 4 : this.data - this.#at > 0.1 ? 3 : 2;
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
    this.#seekEnd = Date.now() + this.seekMs;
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

const flush = async () => {
  for (let i = 0; i < 6; i++) await Promise.resolve();
};
/** Lets time pass and returns the largest distance between films that were both playing. */
async function run(ms, each = () => {}) {
  let most = 0;
  for (let t = 0; t < ms; t += STEP) {
    mock.timers.tick(STEP);
    films.forEach((f) => f.step());
    await flush();
    each();
    if (films.every((f) => !f.paused && !f.seeking && !f.ended)) most = Math.max(most, apart());
  }
  return most;
}
const apart = () => Math.max(...films.map((f) => f.currentTime)) - Math.min(...films.map((f) => f.currentTime));
const FRAME = 1 / 30;

let page;
let shows = [];
function show(list, options) {
  const states = [];
  const s = playTogether(list, { autoplay: true, ...options, onChange: (x) => states.push(x) });
  shows.push(s);
  return Object.defineProperty(s, "states", { value: states });
}
beforeEach(() => {
  mock.timers.enable({ apis: ["setInterval", "setTimeout", "Date"], now: 1_000_000 });
  films = [];
  page = globalThis.document = Object.assign(new EventTarget(), { hidden: false });
});
afterEach(() => {
  shows.forEach((s) => s.stop());
  shows = [];
  delete globalThis.document;
  mock.timers.reset();
});
/** The clock goes on and no timer runs. (setTime would make up for every tick, which no browser does.) */
function sleep(ms) {
  const now = Date.now;
  Date.now = () => now() + ms;
}
function setHidden(yes) {
  page.hidden = yes;
  page.dispatchEvent(new Event("visibilitychange"));
}

test("nothing starts before every film can play through", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film()];
  const s = show([a, b]);
  await run(2000);
  assert.deepEqual([a.paused, a.currentTime, s.state], [true, 0, "loading"]);
  b.data = 2;
  await run(200);
  assert.ok(a.paused, "two seconds are not enough to play through");
  b.data = 10;
  await run(1000);
  assert.deepEqual([a.paused, b.paused, s.state], [false, false, "playing"]);
  assert.ok(apart() < FRAME);
  assert.deepEqual(s.states, ["playing"]);
});

test("a film that runs dry stops the other one, and both go on from the same moment", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 4.5 })];
  const s = show([a, b]);
  await run(4300);
  assert.equal(s.state, "playing");
  let most = 0;
  await run(2000, () => (most = Math.max(most, apart())));
  assert.ok(most < 0.05, `the other film ran ${most} s ahead`);
  assert.deepEqual([a.paused, b.paused, s.state], [true, true, "waiting"]);
  b.data = 10;
  await run(500);
  assert.equal(s.state, "playing");
  assert.ok(apart() < FRAME, "together again half a second after the data came");
});

test("a film that freezes without saying so is noticed", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10 })];
  show([a, b]);
  await run(2000);
  b.speed = 0;
  let back = 0;
  await run(500, () => (back += a.seeking));
  assert.ok(back > 0 && a.currentTime < 2.5, "the other film went back");
  await run(2000, () => assert.ok(apart() < 1.1, "it never runs far ahead"));
  b.speed = 1;
  await run(1500);
  assert.ok(apart() < FRAME);
});

test("a small drift is closed by speed, without a jump", async () => {
  const [a, b] = [new Film({ data: 10, lag: 60 }), new Film({ data: 10 })];
  const s = show([a, b]);
  let seeks = 0;
  await run(300);
  assert.ok(apart() > 0.02, "the test needs a drift");
  await run(900, () => (seeks += a.seeking || b.seeking));
  assert.equal(seeks, 0);
  assert.ok(apart() < 0.01, String(apart()));
  // One clock runs one percent too fast.
  a.speed = 1.01;
  assert.ok((await run(5000)) < 0.02);
  assert.deepEqual(s.states, ["playing"]);
});

test("a large drift is closed by a seek", async () => {
  const [a, b] = [new Film({ data: 10, lag: 400 }), new Film({ data: 10 })];
  show([a, b]);
  await run(500);
  assert.ok(apart() > 0.2);
  a.lag = 0;
  await run(900);
  assert.ok(apart() < FRAME, String(apart()));
});

test("a phone that is always late does not stutter for ever", async () => {
  const [a, b] = [new Film({ data: 10, lag: 250 }), new Film({ data: 10 })];
  const s = show([a, b]);
  let starts = 0;
  let was = true;
  await run(9000, () => {
    if (was && !a.paused) starts++;
    was = a.paused;
  });
  assert.ok(starts <= 4, `${starts} starts in nine seconds`);
  assert.ok(apart() < 0.05, String(apart()));
  assert.equal(s.state, "playing");
});

test("the films loop together, also when one is shorter", async () => {
  for (const short of [10, 9.5]) {
    films = [];
    const [a, b] = [new Film({ data: 10 }), new Film({ data: 10, duration: short })];
    const s = show([a, b]);
    assert.deepEqual([a.loop, b.loop], [false, false]);
    await run(9800);
    assert.ok(a.currentTime > 9.5, "the longer film plays to its end");
    await run(1500);
    assert.ok(a.currentTime > 0.5 && a.currentTime < 2, String(a.currentTime));
    assert.ok(apart() < FRAME);
    assert.deepEqual(s.states, ["playing"], "a loop is not a wait");
  }
});

test("without a loop they stop at the end, and play starts over", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10 })];
  const s = show([a, b], { loop: false });
  await run(11_000);
  assert.ok(s.state === "paused" && a.currentTime > 9.97);
  s.play();
  await run(1000);
  assert.equal(s.state, "playing");
  assert.ok(a.currentTime < 1.1 && apart() < FRAME);
});

test("play, pause and seek move all films", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10 })];
  const s = show([a, b], { autoplay: false });
  await run(300);
  assert.deepEqual([s.state, a.paused, b.paused], ["ready", true, true]);
  s.seek(4);
  await run(200);
  assert.deepEqual([s.state, a.currentTime, b.currentTime], ["ready", 4, 4]);
  s.toggle();
  await run(500);
  assert.equal(s.state, "playing");
  assert.ok(!s.states.includes("waiting"), "a wait of a moment is not worth telling");
  s.pause();
  await run(50);
  assert.deepEqual([s.state, a.paused, b.paused], ["paused", true, true]);
  s.seek(1);
  await run(200);
  assert.deepEqual([s.state, a.currentTime, b.currentTime, a.paused], ["paused", 1, 1, true]);
  s.play(0);
  await run(500);
  assert.ok(s.state === "playing" && a.currentTime < 0.6 && apart() < FRAME);
});

test("pausing while the films load is respected", async () => {
  const [a, b] = [new Film(), new Film()];
  const s = show([a, b]);
  await run(100);
  s.pause();
  a.data = b.data = 10;
  await run(500);
  assert.deepEqual([s.state, a.paused], ["ready", true]);
});

test("a refused start asks for a tap, and the tap starts both", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10, refuse: true })];
  const s = show([a, b]);
  await run(500);
  assert.deepEqual([s.state, a.paused, b.paused], ["blocked", true, true]);
  await run(1000);
  assert.equal(s.state, "blocked");
  b.refuse = false;
  s.play();
  await run(500);
  assert.equal(s.state, "playing");
  assert.ok(apart() < FRAME);
});

test("during a tap every film is told to play at once, because phones allow it only then", async () => {
  const [a, b] = [new Film({ data: 10, refuse: true }), new Film({ data: 10, refuse: true })];
  const s = show([a, b]);
  await run(300);
  const told = [];
  for (const f of [a, b]) {
    const play = f.play.bind(f);
    f.refuse = false;
    f.play = () => (told.push(f), play());
  }
  s.play(5); // a seek comes first, so the real start is after the tap
  assert.ok(told.includes(a) && told.includes(b));
});

test("a film that loads nothing before play() is nudged", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film()];
  const play = b.play.bind(b);
  b.play = () => ((b.data = 10), play());
  const s = show([a, b]);
  await run(3500);
  assert.equal(s.state, "playing");
  assert.ok(apart() < FRAME);
});

test("leaving the tab stops the films, coming back starts them together", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10 })];
  const s = show([a, b]);
  await run(1000);
  setHidden(true);
  // The browser may stop only one of them, or let one run on.
  await run(3000);
  assert.deepEqual([a.paused, b.paused], [true, true]);
  a.currentTime = 3;
  setHidden(false);
  await run(500);
  assert.equal(s.state, "playing");
  assert.ok(apart() < FRAME);
  s.pause();
  setHidden(true);
  setHidden(false);
  await run(300);
  assert.ok(a.paused, "a pause survives the tab switch");
});

test("films wait while something covers them, whenever they or the cover come", async () => {
  for (const [data, before] of [[10, true], [0, true], [10, false], [0, false]]) {
    films = [];
    const list = [new Film({ data }), new Film({ data })];
    let covered = before;
    let told = 0;
    const s = show(list, { covered: () => covered, onTime: () => told++ });
    await run(500);
    covered = true;
    s.look();
    assert.ok(list.every((f) => f.paused), "at once");
    const [at, was] = [list[0].currentTime, told];
    assert.equal(at > 0, data > 0 && !before);
    list.forEach((f) => (f.data = 10));
    await run(4000, () => assert.ok(list.every((f) => f.paused)));
    assert.deepEqual([list[0].currentTime, told], [at, was], "nothing is watched under it");
    covered = false; // nobody calls look()
    await run(500);
    assert.equal(s.state, "playing");
    assert.ok(told > was && apart() < FRAME);
    s.stop();
  }
});

test("a cover changes nothing for films that nobody wants to play", async () => {
  const list = [new Film({ data: 10 }), new Film({ data: 10 })];
  let covered = true;
  const s = show(list, { autoplay: false, covered: () => covered });
  await run(300);
  assert.equal(s.state, "ready");
  covered = false;
  s.look();
  await run(300);
  assert.deepEqual([s.state, list[0].paused], ["ready", true]);
  s.play();
  await run(300);
  s.pause();
  for (covered of [true, false]) (s.look(), await run(300));
  assert.deepEqual([s.state, list[0].paused], ["paused", true]);
});

test("a film that was nudged stops, too, when something covers it", async () => {
  const list = [new Film({ data: 10 }), new Film({ data: 0 })];
  let covered = false;
  const s = show(list, { covered: () => covered });
  await run(3000);
  assert.equal(list[1].paused, false);
  covered = true;
  s.look();
  assert.ok(list[1].paused);
});

test("when the system pauses one film, all of them pause", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10 })];
  const s = show([a, b]);
  await run(1000);
  a.pause();
  await run(100);
  assert.deepEqual([s.state, b.paused], ["paused", true]);
});

test("a broken film stops the others and is named", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10 })];
  const s = show([a, b]);
  await run(1000);
  b.error = {};
  b.say("error");
  await run(100);
  assert.deepEqual([s.state, s.failed, a.paused], ["failed", [1], true]);
  s.play();
  await run(100);
  assert.ok(a.paused);
});

test("a connection that hangs is given up after 15 seconds, but not while there is no address yet", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ networkState: 0 })];
  const s = show([a, b]);
  await run(20_000);
  assert.equal(s.state, "loading");
  b.networkState = 2;
  await run(14_000);
  assert.equal(s.state, "loading");
  await run(2000);
  assert.deepEqual([s.state, s.failed], ["failed", [1]]);
});

test("after stop nothing moves the films any more", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10 })];
  const s = show([a, b]);
  await run(500);
  s.stop();
  const heard = s.states.length;
  await run(1000);
  assert.deepEqual([a.paused, b.paused, s.states.length], [true, true, heard]);
  s.play();
  await run(300);
  assert.ok(a.paused);
});

test("one film alone works the same way", async () => {
  const a = new Film({ data: 10 });
  const s = show([a]);
  await run(10_800);
  assert.equal(s.state, "playing");
  assert.ok(a.currentTime < 1.2);
});

/* Browsers that go to a frame, not to a moment */

for (const [name, a, b] of [
  ["30 frames a second", { snap: 30 }, { snap: 30 }],
  ["a first frame that starts late", { snap: 30, first: 0.033 }, { snap: 30, first: 0.033 }],
  ["only one film starts late, and has another frame rate", { snap: 24, first: 0.042 }, { snap: 30 }],
]) {
  test(`a film that settles on a frame is accepted after one seek: ${name}`, async () => {
    const films = [new Film({ data: 10, ...a }), new Film({ data: 10, ...b })];
    const s = show(films);
    /** Does something, and counts how often each film is sought because of it. */
    const seeks = async (act, ms = 600) => {
      const before = films.map((f) => f.seeks);
      act();
      await run(ms);
      return Math.max(...films.map((f, i) => f.seeks - before[i]));
    };
    assert.ok((await seeks(() => {})) <= 1);
    assert.equal(s.state, "playing");
    for (const to of [2.015, 3.349, 0.001, 0, 7.777]) {
      assert.ok((await seeks(() => s.seek(to))) <= 1, `to ${to}`);
      assert.equal(s.state, "playing", `to ${to}`);
      assert.ok(films[0].currentTime > to + 0.4, `it plays on from ${to}`);
    }
    s.pause();
    assert.ok((await seeks(() => s.seek(5.017))) <= 1);
    assert.equal(s.state, "paused");
    assert.ok((await seeks(() => s.play())) <= 1);
    assert.equal(s.state, "playing");
    // Back from another tab.
    assert.ok((await seeks(() => (setHidden(true), setHidden(false)))) <= 1);
    assert.equal(s.state, "playing");
    // The loop, and a stall.
    assert.ok((await seeks(() => {}, 6000)) <= 2);
    assert.equal(s.state, "playing");
    films[1].data = films[1].currentTime + 0.3;
    assert.ok((await seeks(() => {}, 2000)) <= 1);
    assert.equal(s.state, "waiting");
    films[1].data = 10;
    await run(1500);
    assert.equal(s.state, "playing");
    assert.ok(apart() < FRAME, String(apart()));
  });
}

test("a film that was nudged and has moved on goes back to the others once", async () => {
  const [a, b] = [new Film({ data: 10, snap: 30 }), new Film({ data: 10, snap: 30 })];
  const s = show([a, b]);
  await run(500);
  a.data = b.data = 5.05;
  s.seek(5);
  const play = b.play.bind(b);
  b.play = () => ((b.data = 10), play());
  await run(4000);
  assert.ok(b.currentTime > 6, "the test needs a film that runs on");
  const before = [a.seeks, b.seeks];
  a.data = 10;
  assert.ok((await run(1500)) < FRAME, "they never play apart");
  assert.equal(s.state, "playing");
  assert.deepEqual([a.seeks - before[0], b.seeks - before[1]], [0, 1]);
});

test("a film that knows nothing of itself yet is sent to the others when it does", async () => {
  const [a, b] = [new Film({ data: 10, snap: 30 }), new Film({ snap: 30 })];
  const s = show([a, b], { autoplay: false });
  s.play(4.015);
  await run(500);
  b.data = 10;
  assert.ok((await run(1500)) < FRAME, "they never play apart");
  assert.ok(s.state === "playing" && b.currentTime > 4.5);
});

test("a refusal that comes late, after a tap has started the films, changes nothing", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10 })];
  let refuse;
  const play = a.play.bind(a);
  a.play = () => new Promise((_, no) => (refuse = () => no(Object.assign(new Error("no"), { name: "NotAllowedError" }))));
  const s = show([a, b]);
  await run(100);
  a.play = play;
  s.play(1);
  await run(300);
  assert.equal(s.state, "playing");
  refuse();
  await run(300);
  assert.deepEqual([s.state, a.paused, b.paused], ["playing", false, false]);
});

test("time in a hidden tab does not count as a connection that hangs", async () => {
  for (const autoplay of [true, false]) {
    films = [];
    const s = show([new Film({ data: 10 }), new Film()], { autoplay });
    await run(1000);
    setHidden(true);
    sleep(60_000); // the phone was locked
    setHidden(false);
    await run(10_000);
    assert.equal(s.state, "loading");
    await run(6000);
    assert.equal(s.state, "failed");
  }
});

test("a second film that fails is told, too", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10 })];
  const heard = [];
  const s = playTogether([a, b], { autoplay: true, onChange: (x) => heard.push([x, s.failed]) });
  shows.push(s);
  await run(500);
  s.fail(0);
  s.fail(0);
  s.fail(1);
  assert.deepEqual(heard, [["playing", []], ["failed", [0]], ["failed", [0, 1]]]);
});

test("a computer that slept has not lost a film", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film()];
  const s = show([a, b]);
  await run(5000);
  // Nobody says that the page was away.
  sleep(60_000);
  await run(1000);
  assert.equal(s.state, "loading");
  b.data = 10;
  await run(1000);
  assert.equal(s.state, "playing");
});

// The wall of the home page: many films, of which one must not hold up the others.
const wall = (list, options) => {
  const s = show([], { patience: 1500, ...options });
  s.told = [];
  list.forEach((f) => s.add(f, () => s.told.push(films.indexOf(f)), () => s.told.push(`gone ${films.indexOf(f)}`)));
  return s;
};
const spread = (list) => Math.max(...list.map((f) => f.currentTime)) - Math.min(...list.map((f) => f.currentTime));

test("on the wall the others start without a slow film, and it joins them in step", async () => {
  const [a, b, c] = [new Film({ data: 10 }), new Film({ data: 10 }), new Film()];
  const s = wall([a, b, c]);
  await run(1400);
  assert.deepEqual([a.paused, s.state], [true, "loading"], "they give it a moment");
  await run(400);
  assert.deepEqual([a.paused, b.paused, c.paused, s.state], [false, false, true, "playing"]);
  assert.deepEqual(s.told, [0, 1]);
  c.data = 10;
  await run(2000);
  assert.deepEqual([c.paused, s.told], [false, [0, 1, 2]]);
  assert.ok(spread([a, b, c]) < FRAME, `${spread([a, b, c])} s apart`);
  assert.equal(a.seeks, 0, "the others did not stop for it");
});

test("on the wall a film that runs dry falls out and comes back, and the others go on", async () => {
  const [a, b, c] = [new Film({ data: 10 }), new Film({ data: 10 }), new Film({ data: 4 })];
  wall([a, b, c]);
  await run(4500);
  assert.deepEqual([a.paused, c.paused], [false, true]);
  const at = a.currentTime;
  await run(1000);
  assert.ok(a.currentTime - at > 0.98, "at full speed");
  c.data = 10;
  await run(3000);
  assert.equal(c.paused, false);
  assert.ok(spread([a, b, c]) < FRAME);
});

test("on the wall all wait only when every film is dry", async () => {
  const [a, b] = [new Film({ data: 3 }), new Film({ data: 3 })];
  const s = wall([a, b]);
  await run(5000);
  assert.deepEqual([a.paused, b.paused, s.state], [true, true, "waiting"]);
  a.data = b.data = 10;
  await run(1000);
  assert.equal(s.state, "playing");
  assert.ok(spread([a, b]) < FRAME);
});

test("films come into view and leave it while the others play", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film({ data: 10 })];
  const s = wall([a, b]);
  await run(2000);
  const c = new Film({ data: 10 });
  s.add(c);
  s.remove(a);
  await run(1500);
  assert.deepEqual([a.paused, b.paused, c.paused], [true, false, false]);
  assert.ok(spread([b, c]) < FRAME);
  // A quick scroll replaces all of them. The new ones go on from the same second.
  const at = b.currentTime;
  s.remove(b);
  s.remove(c);
  const d = new Film({ data: 10 });
  s.add(d);
  await run(500);
  assert.equal(d.paused, false);
  assert.ok(d.currentTime >= at && d.currentTime < at + 0.6, `${d.currentTime}, was ${at}`);
});

test("on the wall a broken film leaves, a jump takes all along, and the last one that breaks ends it", async () => {
  const [a, b, c] = [new Film({ data: 10 }), new Film({ data: 10 }), new Film()];
  const s = wall([a, b, c]);
  await run(300);
  c.error = {};
  c.say("error");
  await run(300);
  assert.deepEqual([s.told, s.state], [["gone 2", 0, 1], "playing"]);
  s.seek(8);
  await run(500);
  assert.ok(a.currentTime > 8 && spread([a, b]) < FRAME);
  await run(3000);
  assert.ok(a.currentTime < 3 && !a.paused && spread([a, b]) < FRAME, "it loops together");
  s.fail(0);
  s.fail(0);
  assert.deepEqual([s.told.slice(3), s.state], [["gone 0", "gone 1"], "failed"]);
});

test("on the wall a refused start asks for a tap, and a film that came after the tap stops nobody", async () => {
  const [a, b] = [new Film({ data: 10, refuse: true }), new Film({ data: 10, refuse: true })];
  const s = wall([a, b]);
  await run(500);
  assert.equal(s.state, "blocked");
  a.refuse = b.refuse = false;
  s.play();
  await run(500);
  assert.equal(s.state, "playing");
  s.add(new Film({ data: 10, refuse: true }), undefined, () => s.told.push("gone"));
  await run(1500);
  assert.deepEqual([a.paused, b.paused, s.state, s.told.at(-1)], [false, false, "playing", "gone"]);
  // If the browser refuses those that did play, a tap is needed again. They are not broken.
  a.refuse = b.refuse = true;
  s.seek(1);
  await run(500);
  assert.equal(s.state, "blocked");
});

test("a film that never sends anything does not hold up the wall and is given up", async () => {
  const [a, b] = [new Film({ data: 10 }), new Film()];
  const s = wall([a, b]);
  await run(20_000);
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

test("on the wall a phone that loads only after play() is asked soon, also for films that come later", async () => {
  const [a, b] = [new Idle(), new Idle()];
  const s = wall([a, b]);
  await run(1000);
  assert.equal(s.state, "playing");
  const c = new Idle();
  s.add(c, () => s.told.push("c"));
  await run(2500);
  assert.deepEqual([c.paused, s.told], [false, [0, 1, "c"]]);
  assert.ok(spread([a, b, c]) < FRAME);
});

test("on the wall a film that is too much for the device gives its place back", async () => {
  // This one runs at a third of the speed, whatever is asked of it.
  const [a, b, c] = [new Film({ data: 100, duration: 100 }), new Film({ data: 100, duration: 100 }), new Film({ data: 100, duration: 100, speed: 0.3 })];
  const s = wall([a, b, c]);
  await run(40_000);
  assert.deepEqual([a.paused, b.paused, s.told.at(-1), s.state], [false, false, "gone 2", "playing"]);
  assert.ok(a.currentTime > 39);
});
