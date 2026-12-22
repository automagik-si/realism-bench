// What the voting pages send, and what they say when something goes wrong.
import test, { afterEach } from "node:test";
import assert from "node:assert/strict";
import { sendVote, watchedEnough } from "../src/ballot.ts";

const real = globalThis.fetch;
afterEach(() => {
  globalThis.fetch = real;
});
const answer = (status, body = "{}") => () => Promise.resolve(new Response(body, { status }));

test("a vote is sent once, as JSON, and its answer comes back", async () => {
  const sent = [];
  globalThis.fetch = (url, init) => {
    sent.push([url, init.method, init.headers["Content-Type"], JSON.parse(init.body)]);
    return answer(200, '{"recorded":true,"outcome":"A"}')();
  };
  const body = { pair_id: "p", outcome: "A", fooled_a: false, fooled_b: true, voter: "v" };
  assert.deepEqual(await sendVote("/api/v1/arena/vote", body), { state: "saved", answer: { recorded: true, outcome: "A" } });
  assert.deepEqual(sent, [["/api/v1/arena/vote", "POST", "application/json", body]]);
});

test("only a vote that may not have arrived can be sent again", async () => {
  for (const [status, state] of [[409, "already"], [404, "gone"], [401, "signin"], [500, "failed"], [502, "failed"], [429, "failed"]]) {
    globalThis.fetch = answer(status);
    assert.deepEqual(await sendVote("/x", {}), { state }, String(status));
  }
  globalThis.fetch = () => Promise.reject(new TypeError("no connection"));
  assert.deepEqual(await sendVote("/x", {}), { state: "failed" });
  globalThis.fetch = answer(200, "<html>");
  assert.deepEqual(await sendVote("/x", {}), { state: "failed" });
});

test("voting opens after three seconds or 40% of a film", () => {
  assert.equal(watchedEnough(2.9, 10), false);
  assert.equal(watchedEnough(3, 10), true);
  assert.equal(watchedEnough(2, 5), true);
  assert.equal(watchedEnough(1.9, 5), false);
  assert.equal(watchedEnough(5, NaN), false);
});
