import test from "node:test";
import assert from "node:assert/strict";

import { canCancelRun, cancelActionsLocked, eventsUpToGoalAchieved, findingDetail, findingHeadline, runActionsLocked, runStartLocked } from "./format.ts";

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

test("an active run can always be canceled even with no open or busy work", () => {
  assert.equal(canCancelRun("active", 0, null), true);
  assert.equal(canCancelRun("active", 0, undefined), true);
});

test("paused, achieved, and stalled runs hide the cancel action", () => {
  assert.equal(canCancelRun("paused", 3, "run"), false);
  assert.equal(canCancelRun("achieved", 3, "run"), false);
  assert.equal(canCancelRun("stalled", 3, "run"), false);
});

test("unknown status keeps the legacy open-work condition", () => {
  assert.equal(canCancelRun(undefined, 1, null), true);
  assert.equal(canCancelRun(undefined, 0, "run"), false);
  assert.equal(canCancelRun(undefined, 0, null), false);
});

test("cancel stays available while a run or other action is executing", () => {
  assert.equal(canCancelRun("active", 0, "run"), true);
  assert.equal(canCancelRun("active", 0, "rename"), true);
  assert.equal(canCancelRun("active", 0, "export"), true);
});

test("cancel is disabled while a reopen is continuing the run", () => {
  assert.equal(canCancelRun("active", 0, "reopen"), false);
  assert.equal(cancelActionsLocked("reopen", false), true);
});

test("an active run hides cancel while cancel/delete is already in flight", () => {
  assert.equal(canCancelRun("active", 0, "cancel"), false);
  assert.equal(canCancelRun("active", 0, "delete"), false);
  assert.equal(canCancelRun("active", 0, null, true), false);
  assert.equal(canCancelRun("active", 0, null, false, true), false);
});

test("the shared action lock covers every operation state", () => {
  assert.equal(runActionsLocked("run", false), true);
  assert.equal(runActionsLocked("rename", false), true);
  assert.equal(runActionsLocked("export", false), true);
  assert.equal(runActionsLocked("cancel", false), true);
  assert.equal(runActionsLocked(null, true), true);
  assert.equal(runActionsLocked(null, false, true), true);
  assert.equal(runActionsLocked(null, false), false);
});

test("force only skips the stale reopen state lock", () => {
  assert.equal(runStartLocked("reopen", false, false, true), false);
  assert.equal(runStartLocked("reopen", false, false, false), true);
  // A normal start is still blocked by any other in-flight action.
  assert.equal(runStartLocked("run", false, false, true), true);
  assert.equal(runStartLocked("rename", false, false, true), true);
  assert.equal(runStartLocked("export", false, false, true), true);
  assert.equal(runStartLocked(null, false, false, false), false);
  // Cancel, delete, and other operations always win, even with force.
  assert.equal(runStartLocked("reopen", false, true, true), true);
  assert.equal(runStartLocked("reopen", true, false, true), true);
  assert.equal(runStartLocked("cancel", false, false, true), true);
  assert.equal(runStartLocked("delete", false, false, true), true);
  assert.equal(runStartLocked(null, true, false, true), true);
  assert.equal(runStartLocked(null, false, true, true), true);
});

test("cancel lock ignores a running action", () => {
  assert.equal(cancelActionsLocked("run", false), false);
  assert.equal(cancelActionsLocked("rename", false), false);
  assert.equal(cancelActionsLocked("cancel", false), true);
  assert.equal(cancelActionsLocked(null, true), true);
  assert.equal(cancelActionsLocked(null, false, true), true);
});
