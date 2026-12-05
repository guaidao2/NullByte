import type {
  AppConfig, Asset, AuditEntry, Coverage, Dashboard, Evidence, Event, FindingView,
  Goal, MCPStatus, Project, ProjectDetail, ProjectEdge, ProjectFinding,
  ProjectMemory, ProjectNode, ProjectResponse, ProjectSummary, Run, RunDetail, RunSummary,
  SnapshotView, Task, TaskDetail, AuthStatus, TimelineFinding, TimelineGoal, TimelineSnapshot,
  TimelineFrontier, TimelineOverview, TimelineRecordDetail, TimelineSearchResult,
  TimelineSubtimelineResponse, TeamMessageResponse, TeamMessageScope,
} from "../types";

function arr<T>(value: T[] | null | undefined): T[] {
  return Array.isArray(value) ? value : [];
}

function normalizeRunDetail(detail: RunDetail): RunDetail {
  return {
    ...detail,
    goals: arr(detail.goals),
    constraints: arr(detail.constraints),
    coverage: normalizeCoverage(detail.coverage),
  };
}

function normalizeCoverage(coverage: Coverage | null | undefined): Coverage {
  return {
    total: coverage?.total ?? 0,
    tested: coverage?.tested ?? 0,
    untested: arr(coverage?.untested),
    assets: arr(coverage?.assets),
  };
}

function normalizeSnapshot(view: SnapshotView): SnapshotView {
  const snapshot = view.snapshot;
  return {
    ...view,
    snapshot: {
      ...snapshot,
      goals: arr(snapshot.goals),
      constraints: arr(snapshot.constraints),
      nodes: arr(snapshot.nodes),
      edges: arr(snapshot.edges),
      anchors: arr(snapshot.anchors),
      assets: arr(snapshot.assets),
      evidence: arr(snapshot.evidence),
      flows: arr(snapshot.flows),
      retests: arr(snapshot.retests),
      events: arr(snapshot.events),
      tasks: arr(snapshot.tasks),
    },
    coverage: normalizeCoverage(view.coverage),
    review: { items: arr(view.review?.items) },
  };
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(path, {
    headers: { "Content-Type": "application/json" },
    ...init,
  });
  const text = await res.text();
  let data: any = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = { error: text };
    }
  }
  if (!res.ok) {
    throw new ApiError(data?.error || `${res.status} ${res.statusText}`, res.status);
  }
  return data as T;
}

export class ApiError extends Error {
  status: number;

  constructor(message: string, status: number) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

export const api = {
  health: () => request<{ ok: boolean; version: string; uptimeSeconds: number }>("/api/health"),
  config: () => request<AppConfig>("/api/config"),
  saveConfig: (cfg: AppConfig) =>
    request<AppConfig>("/api/config", { method: "PUT", body: JSON.stringify(cfg) }),
  mcp: () => request<{ servers: MCPStatus[] }>("/api/mcp").then((r) => arr(r.servers)),
  reconnectMCP: () =>
    request<{ ok: boolean; servers: import("../types").MCPStatus[]; error?: string }>("/api/mcp/reconnect", { method: "POST" }),
  testMCP: (server: import("../types").MCPServerConfig) =>
    request<{ ok: boolean; status: MCPStatus; error?: string }>("/api/mcp/test", {
      method: "POST",
      body: JSON.stringify(server),
    }),

  runs: () => request<{ runs: RunSummary[] }>("/api/runs").then((r) => arr(r.runs)),
  run: (id: string) => request<RunDetail>(`/api/runs/${id}`).then(normalizeRunDetail),
  createRun: (body: Record<string, unknown>) =>
    request<{ run: Run; goal: Goal }>("/api/runs", { method: "POST", body: JSON.stringify(body) }),
  renameRun: (id: string, title: string) =>
    request<{ run: Run }>(`/api/runs/${id}`, {
      method: "PATCH",
      body: JSON.stringify({ title }),
    }).then((r) => r.run),
  deleteRun: (id: string) =>
    request<{ deleted: string }>(`/api/runs/${id}`, { method: "DELETE" }),
  exportRun: async (id: string, scope: "timeline" | "full" = "timeline"): Promise<Blob> => {
    const suffix = scope === "full" ? "?scope=full" : "";
    const res = await fetch(`/api/runs/${id}/export${suffix}`);
    if (!res.ok) {
      const text = await res.text();
      let message = text;
      try {
        const data = JSON.parse(text);
        if (data && typeof data.error === "string") message = data.error;
      } catch {
        // Keep the raw body when it is not JSON.
      }
      throw new ApiError(message || `${res.status} ${res.statusText}`, res.status);
    }
    return res.blob();
  },
  timeline: (id: string) => request<TimelineSnapshot>(`/api/runs/${id}/timeline`),
  overview: (id: string, events = 60) =>
    request<TimelineOverview>(`/api/runs/${id}/timeline/overview?events=${events}`),
  frontier: (id: string, assignments = 40, findings = 60) =>
    request<TimelineFrontier>(
      `/api/runs/${id}/timeline/frontier?assignments=${assignments}&findings=${findings}`,
    ),
  record: (id: string, type: "event" | "finding" | "assignment", recordId: string) =>
    request<TimelineRecordDetail>(
      `/api/runs/${id}/timeline/get?type=${type}&id=${encodeURIComponent(recordId)}`,
    ),
  search: (
    id: string,
    params: {
      q?: string;
      type?: "event" | "finding" | "all";
      kind?: string;
      actor?: string;
      status?: string;
      limit?: number;
    } = {},
  ) => {
    const query = new URLSearchParams();
    if (params.q?.trim()) query.set("q", params.q.trim());
    if (params.type && params.type !== "all") query.set("type", params.type);
    if (params.kind) query.set("kind", params.kind);
    if (params.actor) query.set("actor", params.actor);
    if (params.status) query.set("status", params.status);
    query.set("limit", String(params.limit ?? 40));
    return request<TimelineSearchResult>(`/api/runs/${id}/timeline/search?${query.toString()}`);
  },
  subtimeline: (id: string, assignmentId: string, last = 200) =>
    request<TimelineSubtimelineResponse>(
      `/api/runs/${id}/subtimeline/${encodeURIComponent(assignmentId)}?last=${last}`,
    ),
  teamMessages: (
    id: string,
    params: { scope?: TeamMessageScope; kinds?: string[]; limit?: number } = {},
  ) => {
    const query = new URLSearchParams();
    if (params.scope && params.scope !== "all") query.set("scope", params.scope);
    if (params.kinds?.length) query.set("kinds", params.kinds.join(","));
    query.set("limit", String(params.limit ?? 20));
    return request<TeamMessageResponse>(`/api/runs/${id}/team/messages?${query.toString()}`);
  },
  timelineRun: (id: string) =>
    request<{ plans: unknown[]; ran: number; goal?: TimelineGoal; canceled?: boolean; paused?: boolean; timedOut?: boolean }>(
      `/api/runs/${id}/timeline/run`,
      { method: "POST" },
    ),
  timelineCancel: (id: string) =>
    request<{ canceled: number }>(`/api/runs/${id}/timeline/cancel`, { method: "POST" }),
  timelinePauseBatch: (id: string) =>
    request<{ paused: boolean }>(`/api/runs/${id}/timeline/pause-batch`, { method: "POST" }),
  timelineReopen: (id: string, reason: string) =>
    request<{ goal: TimelineGoal }>(`/api/runs/${id}/timeline/reopen`, {
      method: "POST",
      body: JSON.stringify({ reason }),
    }),
  timelineHint: (id: string, text: string, target?: string) =>
    request<{ finding: TimelineFinding }>(`/api/runs/${id}/timeline/hint`, {
      method: "POST",
      body: JSON.stringify({ text, target: target ?? "" }),
    }),
  snapshot: (id: string) => request<SnapshotView>(`/api/runs/${id}/snapshot`).then(normalizeSnapshot),
  findings: (id: string) =>
    request<{ findings: FindingView[] }>(`/api/runs/${id}/findings`).then((r) => arr(r.findings)),
  assets: (id: string) =>
    request<{ coverage: Coverage; assets: Asset[] }>(`/api/runs/${id}/assets`).then((r) => ({
      coverage: normalizeCoverage(r.coverage),
      assets: arr(r.assets),
    })),
  evidence: (id: string) =>
    request<{ evidence: Evidence[] }>(`/api/runs/${id}/evidence`).then((r) => arr(r.evidence)),
  report: (id: string) =>
    request<{ markdown: string }>(`/api/runs/${id}/report`).then((r) => r.markdown),
  events: (id: string) =>
    request<{ events: Event[] }>(`/api/runs/${id}/events`).then((r) => arr(r.events)),
  tasks: (id: string) =>
    request<{ tasks: Task[] }>(`/api/runs/${id}/tasks`).then((r) => arr(r.tasks)),
  addGoal: (id: string, text: string, acceptance: string) =>
    request<Goal>(`/api/runs/${id}/goals`, {
      method: "POST",
      body: JSON.stringify({ text, acceptance }),
    }),
  audit: (id: string) =>
    request<{ audit: AuditEntry[] }>(`/api/runs/${id}/audit`).then((r) => arr(r.audit)),

  dashboard: () => request<Dashboard>("/api/dashboard"),
  projects: () =>
    request<{ projects: ProjectSummary[] }>("/api/projects").then((r) => arr(r.projects)),
  createProject: (body: Record<string, unknown>) =>
    request<Project>("/api/projects", { method: "POST", body: JSON.stringify(body) }),
  project: (id: string) => request<ProjectResponse>(`/api/projects/${id}`),
  updateProject: (id: string, body: Record<string, unknown>) =>
    request<Project>(`/api/projects/${id}`, { method: "PUT", body: JSON.stringify(body) }),
  deleteProject: (id: string) =>
    request<{ deleted: string }>(`/api/projects/${id}`, { method: "DELETE" }),
  projectConversations: (id: string) =>
    request<{ conversations: Run[]; running: Record<string, boolean> }>(
      `/api/projects/${id}/conversations`,
    ),
  createProjectConversation: (id: string, body: Record<string, unknown>) =>
    request<{ run: Run; goal: Goal }>(`/api/projects/${id}/conversations`, {
      method: "POST",
      body: JSON.stringify(body),
    }),
  projectBoard: (id: string) =>
    request<{ nodes: ProjectNode[]; edges: ProjectEdge[]; memory: ProjectMemory[] }>(
      `/api/projects/${id}/board`,
    ),
  writeBoard: (id: string, body: Record<string, unknown>) =>
    request<{ node: ProjectNode; memory: ProjectMemory | null }>(`/api/projects/${id}/board`, {
      method: "POST",
      body: JSON.stringify(body),
    }),
  projectMemory: (id: string) =>
    request<{ memory: ProjectMemory[] }>(`/api/projects/${id}/memory`).then((r) => arr(r.memory)),
  writeMemory: (id: string, body: Record<string, unknown>) =>
    request<ProjectMemory>(`/api/projects/${id}/memory`, {
      method: "POST",
      body: JSON.stringify(body),
    }),
  allFindings: () =>
    request<{ findings: ProjectFinding[] }>("/api/findings").then((r) => arr(r.findings)),
  setFindingStatus: (id: string, state: string) =>
    request<{ id: string; state: string }>(`/api/findings/${id}/status`, {
      method: "POST",
      body: JSON.stringify({ state }),
    }),
  allAssets: () => request<{ assets: Asset[] }>("/api/assets").then((r) => arr(r.assets)),
  allTasks: () => request<{ tasks: Task[] }>("/api/tasks").then((r) => arr(r.tasks)),
  taskDetail: (id: string) => request<TaskDetail>(`/api/tasks/${id}`),
  cancelTask: (id: string) =>
    request<{ ok: boolean; id: string }>(`/api/tasks/${id}/cancel`, { method: "POST" }),

  authStatus: () => request<AuthStatus>("/api/auth/status"),
  login: (password: string) =>
    request<AuthStatus>("/api/auth/login", { method: "POST", body: JSON.stringify({ password }) }),
  logout: () => request<{ ok: boolean }>("/api/auth/logout", { method: "POST" }),
  setPassword: (body: Record<string, unknown>) =>
    request<AuthStatus>("/api/auth/password", { method: "POST", body: JSON.stringify(body) }),
};
