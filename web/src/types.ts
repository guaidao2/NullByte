export interface ModeMeta {
  id: string;
  name: string;
  tagline: string;
  roles: string[];
  toolCount: number;
  description: string;
}

export interface RoleMeta {
  code: string;
  name: string;
  description: string;
  prompt: string;
  tools: string[];
  modes: string[];
  model?: string;
}

export interface MainPromptMeta {
  id: string;
  name: string;
  tagline: string;
  prompt: string;
  tools: string[];
  roles: string[];
  model?: string;
}

export interface Run {
  id: string;
  projectId: string;
  title: string;
  mode: string;
  target: string;
  objective: string;
  authorization: string;
  scope: string;
  status: string;
  providerId: string;
  model: string;
  goalMode?: boolean;
  sessionArchive?: boolean;
  createdAt: string;
  updatedAt: string;
  autoTurns: number;
  lastUserAt: string;
}

export interface RunSummary extends Run {
  goals: number;
  openGoals: number;
  intents: number;
  facts: number;
  findings: number;
  running: boolean;
}

export interface Goal {
  id: string;
  runId: string;
  text: string;
  acceptance: string;
  status: string;
  evidenceIds: string[];
  createdAt: string;
  updatedAt: string;
}

export interface Constraint {
  id: string;
  runId: string;
  kind: string;
  text: string;
  origin: string;
  active: boolean;
  createdAt: string;
}

export interface ToolCall {
  id: string;
  name: string;
  arguments: unknown;
}

export interface Message {
  id: string;
  sessionId: string;
  runId: string;
  role: "user" | "assistant" | "tool" | string;
  content: string;
  reasoning?: string;
  toolCalls?: ToolCall[] | null;
  toolCallId?: string;
  name?: string;
  visible: boolean;
  pending?: boolean;
  createdAt: string;
}

export interface GraphNode {
  id: string;
  runId: string;
  kind: string;
  payload: Record<string, any>;
  state: string;
  priority: number;
  origin: string;
  owner: string;
  createdAt: string;
  updatedAt: string;
  completedAt?: string;
}

export interface Edge {
  id: string;
  runId: string;
  srcId: string;
  dstId: string;
  rel: string;
  createdAt: string;
}

export interface Anchor {
  nodeId: string;
  assetId: string;
}

export interface Asset {
  id: string;
  type: string;
  value: string;
  identifier: string;
  parentId?: string;
  company: string;
  meta: string;
  firstSeenRun: string;
  lastSeen: string;
  createdAt: string;
}

export interface AssetCoverage extends Asset {
  tested: boolean;
}

export interface Coverage {
  total: number;
  tested: number;
  untested: Asset[];
  assets: AssetCoverage[];
  [key: string]: unknown;
}

export interface Evidence {
  id: string;
  runId: string;
  kind: string;
  label: string;
  sha256: string;
  size: number;
  channel: string;
  layers: string[];
  refPath: string;
  createdAt: string;
  preview?: string;
}

export interface Flow {
  id: string;
  runId: string;
  source: string;
  transform: string;
  sink: string;
  confidence: number;
  evidenceIds: string[];
  createdAt: string;
}

export interface Retest {
  id: string;
  runId: string;
  findingId: string;
  status: string;
  verdict: string;
  notes: string;
  evidenceIds: string[];
  createdAt: string;
  finishedAt?: string;
}

export interface Task {
  id: string;
  runId: string;
  parentId: string;
  nodeId: string;
  role: string;
  title: string;
  status: string;
  budget: number;
  inbox: { text: string; at: string }[];
  result: string;
  error: string;
  createdAt: string;
  startedAt?: string;
  finishedAt?: string;
}

export interface TaskDetail {
  task: Task;
  run: Run;
  project: Project;
  events: Event[];
}

export interface Event {
  id: string;
  runId: string;
  taskId: string;
  kind: string;
  tool: string;
  summary: string;
  detail: string;
  messageId?: string;
  reasoning?: string;
  toolCalls?: ToolCall[];
  createdAt: string;
}

export interface AuditEntry {
  id: string;
  runId: string;
  taskId: string;
  tool: string;
  action: string;
  reason: string;
  command: string;
  createdAt: string;
}

export interface RunDetail {
  run: Run;
  goals: Goal[];
  constraints: Constraint[];
  counts: Record<string, number>;
  coverage: Coverage;
  running: boolean;
  mode: { id: string; name: string; tagline: string; roles: string[] };
}

export interface ReviewItem {
  kind: string;
  ref: string;
  status: string;
  text: string;
}

export interface Snapshot {
  run: Run;
  goals: Goal[];
  constraints: Constraint[];
  nodes: GraphNode[];
  edges: Edge[];
  anchors: Anchor[];
  assets: Asset[];
  evidence: Evidence[];
  flows: Flow[];
  retests: Retest[];
  events: Event[];
  tasks: Task[];
}

export interface SnapshotView {
  snapshot: Snapshot;
  coverage: Coverage;
  review: { items: ReviewItem[] };
  running: boolean;
}

export interface FindingPayload {
  vulnclass?: string;
  title: string;
  severity: string;
  summary?: string;
  description?: string;
  impact?: string;
  trustBoundary?: string;
  reproducibleSteps: string[];
  evidenceIds?: string[];
  assetIds?: string[];
  reportMarkdown?: string;
}

export interface FindingView {
  id: string;
  state: string;
  createdAt: string;
  finding: FindingPayload;
  evidence: Evidence[];
}

export interface ProviderConfig {
  id: string;
  kind: string;
  baseUrl: string;
  apiKey: string;
  model: string;
  maxTokens?: number;
  maxTokensField?: string;
  contextWindow?: number;
  reasoningMode?: string;
  reasoningEffort?: string;
  reasoningProfile?: string;
  temperature?: number;
  temperatureSet?: boolean;
}

export interface MCPServerConfig {
  id: string;
  transport: string;
  command?: string;
  args?: string[];
  env?: Record<string, string>;
  url?: string;
  headers?: Record<string, string>;
  enabled: boolean;
}

export interface MCPStatus {
  id: string;
  transport: string;
  state: string;
  error?: string;
  tools: number;
  toolNames?: string[];
}

export interface AppConfig {
  listen: string;
  dataDir: string;
  workspace: string;
  skills: string[];
  providers: ProviderConfig[];
  activeProvider: string;
  mcp: MCPServerConfig[];
  auth: { enabled: boolean; username: string; sessionDays: number; passwordHash?: string; secret?: string };
  runtime: {
    maxIterations: number;
    maxOutputTokens: number;
    maxAutoTurns: number;
    contextMessages: number;
    contextWindow: number;
    toolResultChars: number;
    autoContinue: boolean;
    autoContinueWaitSeconds: number;
    timelineWorkers: number;
    timelineAssignments: number;
    timelineEvents: number;
    /** Soft budget per assignment in seconds; 0 = no soft budget. */
    timelineAssignmentSoftSeconds: number;
    /** Hard child-process timeout in seconds; 0 = no hard cap. */
    timelineAssignmentHardSeconds: number;
    /** Whole-run wall clock in seconds; 0 = no run cap. */
    timelineRunWallSeconds: number;
    /** Cap on conclude's read-only tool steps; 0 = no step cap. */
    timelineConcludeSteps: number;
    /** Tool subevents retained per assignment; 0 = retain all. */
    timelineSubEventRetention: number;
    /** Initial exploration budget in seconds; 0 = exploration off. */
    timelineBootstrapSeconds: number;
    /** Planner read-loop wall clock in seconds; 0 = no wall clock. */
    plannerReadSeconds: number;
    /** First-token stream deadline in seconds; 0 = disabled. */
    streamFirstTokenSeconds: number;
    /** Idle gap between stream deltas in seconds; 0 = disabled. */
    streamIdleSeconds: number;
    /** Extra stream attempts after the first one; 0 = no retry. */
    streamMaxRetries: number;
    /** Cumulative stream attempt/retry budget in seconds; 0 = no budget. */
    streamRetryBudgetSeconds: number;
    /** Total wall clock cap on one stream attempt in seconds; 0 = no cap. */
    streamAttemptMaxSeconds: number;
  };
}

export interface Project {
  id: string;
  name: string;
  nkey: string;
  description: string;
  authorization: string;
  scope: string;
  status: string;
  createdAt: string;
  updatedAt: string;
}

export interface ProjectSummary extends Project {
  conversations: number;
  findings: number;
  openGoals: number;
  assets: number;
  lastActivity: string;
}

export interface ProjectNode {
  id: string;
  projectId: string;
  conversationId: string;
  kind: string;
  payload: Record<string, any>;
  state: string;
  priority: number;
  pinned: boolean;
  visibility: string;
  origin: string;
  owner: string;
  sourceNodeId: string;
  createdAt: string;
  updatedAt: string;
}

export interface ProjectEdge {
  id: string;
  projectId: string;
  srcId: string;
  dstId: string;
  rel: string;
  createdAt: string;
}

export interface ProjectMemory {
  id: string;
  projectId: string;
  key: string;
  value: string;
  kind: string;
  sourceNodeId: string;
  updatedBy: string;
  updatedAt: string;
}

export interface ProjectFinding {
  id: string;
  projectId: string;
  projectName: string;
  conversationId: string;
  conversationTitle: string;
  payload: FindingPayload;
  state: string;
  createdAt: string;
}

export interface ProjectDetail {
  project: Project;
  conversations: Run[];
  assets: Asset[];
  board: ProjectNode[];
  edges: ProjectEdge[];
  memory: ProjectMemory[];
  findings: ProjectFinding[];
  coverage: Coverage;
}

export interface ProjectResponse {
  project: ProjectDetail;
  running: Record<string, boolean>;
}

export interface ToolCount {
  tool: string;
  count: number;
}

export interface ProjectFact {
  id: string;
  projectId: string;
  projectName: string;
  conversationId: string;
  conversationTitle: string;
  payload: Record<string, any>;
  state: string;
  createdAt: string;
}

export interface Capabilities {
  mcpTools: number;
  mcpOnline: number;
  agents: number;
  modes: number;
}

export interface Dashboard {
  projects: number;
  conversations: number;
  running: number;
  findings: number;
  openGoals: number;
  assets: number;
  toolCalls: number;
  riskScore: number;
  severity: Record<string, number>;
  statusCounts: Record<string, number>;
  toolCounts: ToolCount[];
  recentFindings: ProjectFinding[];
  recentFacts: ProjectFact[];
  recentEvents: Event[];
  capabilities: Capabilities;
}

export interface AuthStatus {
  enabled: boolean;
  authenticated: boolean;
  username: string;
}

// ---- Timeline / evidence-native kernel ----

export interface TimelineGoal {
  id: string;
  runId: string;
  description: string;
  acceptance?: string;
  status: string;
  achievedAt?: string;
  reopenedAt?: string;
  reopenReason?: string;
  createdAt: string;
  updatedAt: string;
}

export interface TimelineEvent {
  id: string;
  runId: string;
  ts: string;
  actor: string;
  kind: string;
  target?: string;
  summary?: string;
  body?: string;
  evidenceIds?: string[];
  findingId?: string;
  hash?: string;
}

export interface TimelineFinding {
  id: string;
  runId: string;
  ts: string;
  actor: string;
  kind: string;
  title: string;
  /** One-sentence graph-facing face of the fact; title is the short label. */
  summary?: string;
  /** Long evidence / commands only the executor needs. */
  detail?: string;
  /** host | service | cred | vuln | loot | flag | observation | negative … */
  factKind?: string;
  /** Flat string facts, e.g. { host: "10.0.0.5", port: "80" }. */
  data?: Record<string, string>;
  target?: string;
  /** Legacy long body kept for rows written before detail existed. */
  body?: string;
  evidenceIds?: string[];
  /** Assignment that produced this fact, when the kernel recorded it. */
  sourceAssignmentId?: string;
  status: string;
  /** Derived by the backend: no evidence-backed verification yet. */
  unverified?: boolean;
}

export interface TimelineAssignment {
  id: string;
  runId: string;
  target: string;
  objective: string;
  context?: string;
  /** "solve" for normal work, "bootstrap" for the first discovery-only pass. */
  phase?: string;
  /** Worker role the planner asked for; the kernel defaults this to "solver". */
  role?: string;
  /** Fact IDs this intent depends on. */
  fromFindings?: string[];
  /** The fact this assignment produced, once it is done. */
  toFinding?: string;
  status: string;
  worker?: string;
  claimedAt?: string;
  createdAt: string;
  updatedAt: string;
}

export interface TimelineSnapshot {
  goal: TimelineGoal;
  events: TimelineEvent[];
  findings: TimelineFinding[];
  assignments: TimelineAssignment[];
}

/**
 * One tool-call record on an assignment's subtimeline. It is a separate,
 * retention-capped console: it never appears in the main timeline snapshot or
 * the planner prompt.
 */
export interface TimelineSubEvent {
  id: string;
  runId: string;
  assignmentId: string;
  ts: string;
  tool: string;
  argsSummary?: string;
  resultSummary?: string;
  exitCode?: number;
  hasExit?: boolean;
  stdoutBytes?: number;
  stderrBytes?: number;
  durationMs?: number;
  rawSha256?: string;
  error?: string;
}

// ---- Bounded console reads (docs/CONSOLE_UI.md) ----
// The chronology never loads the whole timeline. These shapes are the bounded
// projections it actually renders.

export interface TimelineOverviewCounts {
  events: number;
  evidence: number;
  findings: number;
  assignments: number;
  openAssignments: number;
  findingsByKind: Record<string, number>;
  findingsByStatus: Record<string, number>;
  assignmentsByStatus: Record<string, number>;
}

export interface TimelineOverview {
  goal: TimelineGoal;
  counts: TimelineOverviewCounts;
  activeAssignments: TimelineAssignment[];
  recentGoalCandidate?: TimelineEvent | null;
  /** Newest `bounds.eventLimit` events, chronological order. */
  recentEvents: TimelineEvent[];
  latestEventSeq: number;
  bounds: { eventLimit: number; eventsTruncated: boolean };
}

export interface TimelineFrontier {
  /** Pending + running assignments, newest first. */
  assignments: TimelineAssignment[];
  /** Newest findings, newest first. */
  findings: TimelineFinding[];
  counts: {
    assignments: number;
    openAssignments: number;
    findings: number;
    findingsByStatus: Record<string, number>;
  };
  bounds: {
    assignmentLimit: number;
    findingLimit: number;
    assignmentsTruncated: boolean;
    findingsTruncated: boolean;
  };
}

export interface TimelineSearchItem {
  type: "event" | "finding";
  event?: TimelineEvent;
  finding?: TimelineFinding;
}

export interface TimelineSearchResult {
  items: TimelineSearchItem[];
  totals: { events: number; findings: number };
  returned: number;
  limit: number;
  truncated: boolean;
}

export interface TimelineSubtimelineMeta {
  assignmentId: string;
  total: number;
  retention: number;
}

export interface TimelineSubtimelineResponse extends TimelineSubtimelineMeta {
  events: TimelineSubEvent[];
  returned: number;
  truncated: boolean;
}

/** One record plus its bounded neighbourhood, returned by /timeline/get. */
export interface TimelineRecordDetail {  type: "event" | "finding" | "assignment";
  event?: TimelineEvent;
  finding?: TimelineFinding;
  assignment?: TimelineAssignment;
  evidence?: TimelineEvent[];
  related?: TimelineEvent[];
  /** Main-timeline events attributable to the record's source assignment. */
  assignmentEvents?: TimelineEvent[];
  provenance?: TimelineEvent[];
  dependents?: TimelineAssignment[];
  sourceAssignment?: TimelineAssignment;
  fromFindingsData?: TimelineFinding[];
  toFindingData?: TimelineFinding;
  subtimeline?: TimelineSubtimelineMeta;
  bounds?: {
    linkLimit?: number;
    evidenceTruncated?: boolean;
    relatedCapped?: boolean;
    dependentsCapped?: boolean;
    fromTruncated?: boolean;
  };
}

// ---- War Room (team messages) ----
// Team messages live in their own append-only table. The human console reads a
// bounded page; private messages are shown here for the operator but are never
// fed to the planner or mixed into the main timeline.

export type TeamMessageScope = "all" | "broadcast" | "private";

export type TeamIntelKind =
  | "attack_vector"
  | "patch"
  | "credential"
  | "dead_end"
  | "flag"
  | "ask";

export interface TeamMessageView {
  id: string;
  /** Worker that posted the message. */
  source: string;
  assignmentId?: string;
  scope: "broadcast" | "private";
  kind: string;
  intelKind?: TeamIntelKind | string;
  objectiveKind?: string;
  text: string;
  recipient?: string;
  evidenceIds?: string[];
  createdAt: string;
  exploitableOnPeer: boolean;
}

export interface TeamMessageResponse {
  messages: TeamMessageView[];
  total: number;
  returned: number;
  limit: number;
  truncated: boolean;
  scope: TeamMessageScope;
  kinds: string[];
}