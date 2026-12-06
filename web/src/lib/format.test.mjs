import test from "node:test";
import assert from "node:assert/strict";

import { findingDetail, findingHeadline } from "./format.ts";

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
