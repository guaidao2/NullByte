import test from "node:test";
import assert from "node:assert/strict";

import { eventsUpToGoalAchieved, findingDetail, findingHeadline } from "./format.ts";

test("unverified findings strip the backend marker once", () => {
  const finding = {
    unverified: true,
    summary: "[unverified] upload accepted",
    detail: "[unverified] raw log line",
  };
  assert.equal(findingHeadline(finding), "upload accepted");
  assert.equal(findingDetail(finding), "raw log line");
});

test("verified findings keep a literal [unverified] prefix", () => {
  const finding = {
    unverified: false,
    summary: "[unverified] literally part of the text",
    detail: "[unverified] literal detail",
  };
  assert.equal(findingHeadline(finding), "[unverified] literally part of the text");
  assert.equal(findingDetail(finding), "[unverified] literal detail");
});

test("missing unverified flag is treated as verified", () => {
  assert.equal(
    findingHeadline({ summary: "[unverified] body text" }),
    "[unverified] body text",
  );
});

const timelineEvents = [
  { id: "e1", kind: "assignment" },
  { id: "e2", kind: "goal_achieved" },
  { id: "e3", kind: "run_canceled" },
  { id: "e4", kind: "message" },
];

test("events after goal_achieved are hidden once the goal is achieved", () => {
  const visible = eventsUpToGoalAchieved(timelineEvents, true);
  assert.deepEqual(visible.map((event) => event.id), ["e1", "e2"]);
});

test("events before goal_achieved are kept", () => {
  const visible = eventsUpToGoalAchieved(timelineEvents, true);
  assert.ok(visible.some((event) => event.id === "e1"));
  assert.ok(visible.some((event) => event.id === "e2"));
});

test("an open goal leaves the timeline unchanged", () => {
  assert.deepEqual(eventsUpToGoalAchieved(timelineEvents, false), timelineEvents);
});

test("no goal_achieved event leaves the timeline unchanged", () => {
  const events = timelineEvents.filter((event) => event.kind !== "goal_achieved");
  assert.deepEqual(eventsUpToGoalAchieved(events, true), events);
});

test("goal_achieved as the last event keeps every event", () => {
  const events = timelineEvents.slice(0, 2);
  assert.deepEqual(eventsUpToGoalAchieved(events, true), events);
});

test("a reopened goal shows the full timeline including the reopen", () => {
  const events = [
    { id: "g1", kind: "goal_achieved" },
    { id: "r1", kind: "goal_reopened" },
    { id: "e1", kind: "message" },
  ];
  assert.deepEqual(eventsUpToGoalAchieved(events, false), events);
});

test("a reopen followed by a new achievement truncates at the latest goal", () => {
  const events = [
    { id: "g1", kind: "goal_achieved" },
    { id: "r1", kind: "goal_reopened" },
    { id: "e1", kind: "message" },
    { id: "g2", kind: "goal_achieved" },
    { id: "late", kind: "run_canceled" },
  ];
  const visible = eventsUpToGoalAchieved(events, true);
  assert.deepEqual(visible.map((event) => event.id), ["g1", "r1", "e1", "g2"]);
});

test("an inconsistent achieved status after a reopen does not hide events", () => {
  const events = [
    { id: "g1", kind: "goal_achieved" },
    { id: "r1", kind: "goal_reopened" },
    { id: "e1", kind: "message" },
  ];
  assert.deepEqual(eventsUpToGoalAchieved(events, true), events);
});
