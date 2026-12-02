import { useCallback, useEffect, useState, type FormEvent } from "react";
import "./App.css";

interface HealthResponse {
  status: string;
  service: string;
  message: string;
}

interface AuthUser {
  id: string;
  email: string;
  role: "admin" | "member";
  created_at: string;
}

interface Job {
  id: string;
  name: string;
  description: string;
  status: string;
  schedule_type: string;
  interval_seconds?: number;
  payload: unknown;
  run_at: string;
  retry_at?: string;
  attempts: number;
  max_attempts: number;
  started_at?: string;
  finished_at?: string;
  last_error?: string;
  created_at: string;
  updated_at: string;
}

interface JobRun {
  id: string;
  job_id: string;
  scheduled_for: string;
  attempt: number;
  status: string;
  started_at: string;
  finished_at?: string;
  output?: string;
  error?: string;
}

interface Worker {
  worker_id: string;
  hostname: string;
  process_id: number;
  status: "idle" | "running" | "stale" | "stopped";
  current_job_id?: string;
  started_at: string;
  last_seen_at: string;
}

type AppPage = "overview" | "jobs" | "create" | "workflows" | "workers";

const appPages: AppPage[] = ["overview", "jobs", "create", "workflows", "workers"];

function getPageFromHash(): AppPage {
  const page = window.location.hash.replace(/^#\/?/, "") as AppPage;
  return appPages.includes(page) ? page : "overview";
}

function formatDate(value?: string) {
  if (!value) return "Not scheduled";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return new Intl.DateTimeFormat(undefined, {
    dateStyle: "medium",
    timeStyle: "short",
  }).format(date);
}

function toLocalDateTime(value?: string) {
  const date = value ? new Date(value) : new Date(Date.now() + 60_000);
  if (Number.isNaN(date.getTime())) return "";
  const local = new Date(date.getTime() - date.getTimezoneOffset() * 60_000);
  return local.toISOString().slice(0, 16);
}

async function responseError(response: Response) {
  const text = await response.text();
  return text.trim() || `Request failed (${response.status}).`;
}

function WorkflowPage({ jobs }: { jobs: Job[] }) {
  const candidates = jobs.filter((job) => job.schedule_type === "one_time" && job.status !== "failed");
  const children = jobs.filter((job) => job.schedule_type === "one_time" && job.status === "pending");
  const [jobID, setJobID] = useState("");
  const [dependencyIDs, setDependencyIDs] = useState<string[]>([]);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");

  useEffect(() => {
    if (!children.some((job) => job.id === jobID)) setJobID(children[0]?.id ?? "");
  }, [children, jobID]);

  useEffect(() => {
    if (!jobID) { setDependencyIDs([]); return; }
    let active = true;
    setLoading(true);
    setError("");
    void fetch(`/api/v1/jobs/${jobID}/dependencies`)
      .then(async (response) => {
        if (!response.ok) throw new Error(await responseError(response));
        const ids = await response.json() as string[];
        if (active) setDependencyIDs(ids);
      })
      .catch((reason) => { if (active) setError(reason instanceof Error ? reason.message : "Could not load dependencies."); })
      .finally(() => { if (active) setLoading(false); });
    return () => { active = false; };
  }, [jobID]);

  async function saveWorkflow(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setSaving(true);
    setError("");
    setMessage("");
    try {
      const response = await fetch(`/api/v1/jobs/${jobID}/dependencies`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ depends_on_job_ids: dependencyIDs }),
      });
      if (!response.ok) throw new Error(await responseError(response));
      setMessage("Workflow dependencies saved.");
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "Could not save workflow.");
    } finally {
      setSaving(false);
    }
  }

  return <section className="panel workflow-panel">
    <div className="panel-heading"><div><p className="eyebrow">DEPENDENCY GRAPH</p><h2>Job workflows</h2></div></div>
    {children.length === 0 ? <div className="empty-state"><strong>No pending one-time jobs</strong><p>Create a pending one-time job to add workflow dependencies.</p></div> : <form className="job-form" onSubmit={saveWorkflow}>
      <label htmlFor="workflow-job">Job that waits</label>
      <select id="workflow-job" value={jobID} onChange={(event) => setJobID(event.target.value)}>
        {children.map((job) => <option key={job.id} value={job.id}>{job.name}</option>)}
      </select>
      <label htmlFor="workflow-dependencies">Prerequisites <span>Every selected job must succeed first</span></label>
      <select id="workflow-dependencies" multiple value={dependencyIDs} onChange={(event) => setDependencyIDs(Array.from(event.target.selectedOptions, (option) => option.value))} size={Math.min(7, Math.max(3, candidates.length))} disabled={loading}>
        {candidates.filter((job) => job.id !== jobID).map((job) => <option key={job.id} value={job.id}>{job.name} · {job.status}</option>)}
      </select>
      <p className="payload-help">Select multiple prerequisites with Ctrl (Windows) or Command (Mac). The scheduler releases this job after all selected prerequisites succeed. A failed prerequisite fails this job.</p>
      {error && <p className="form-message error-message" role="alert">{error}</p>}
      {message && <p className="form-message success-message" role="status">{message}</p>}
      <button className="primary-button workflow-save" type="submit" disabled={saving || loading}>{saving ? "Saving…" : loading ? "Loading…" : "Save dependencies"}</button>
    </form>}
  </section>;
}

function App() {
  const [page, setPage] = useState<AppPage>(getPageFromHash);
  const [user, setUser] = useState<AuthUser | null>(null);
  const [authLoading, setAuthLoading] = useState(true);
  const [authMode, setAuthMode] = useState<"login" | "register">("login");
  const [authEmail, setAuthEmail] = useState("");
  const [authPassword, setAuthPassword] = useState("");
  const [authSubmitting, setAuthSubmitting] = useState(false);
  const [authError, setAuthError] = useState("");
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [healthError, setHealthError] = useState("");
  const [jobs, setJobs] = useState<Job[]>([]);
  const [jobsLoading, setJobsLoading] = useState(true);
  const [jobsError, setJobsError] = useState("");
  const [editingJobId, setEditingJobId] = useState<string | null>(null);
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [scheduleType, setScheduleType] = useState("one_time");
  const [intervalMinutes, setIntervalMinutes] = useState("5");
  const [runAt, setRunAt] = useState(() => toLocalDateTime());
  const [payloadText, setPayloadText] = useState('{"type":"log","message":"Job ran"}');
  const [maxAttempts, setMaxAttempts] = useState("3");
  const [submitting, setSubmitting] = useState(false);
  const [formError, setFormError] = useState("");
  const [successMessage, setSuccessMessage] = useState("");
  const [expandedHistory, setExpandedHistory] = useState<string | null>(null);
  const [runsByJob, setRunsByJob] = useState<Record<string, JobRun[]>>({});
  const [historyLoading, setHistoryLoading] = useState<string | null>(null);
  const [historyError, setHistoryError] = useState("");
  const [workers, setWorkers] = useState<Worker[]>([]);
  const [workersLoading, setWorkersLoading] = useState(true);
  const [workersError, setWorkersError] = useState("");

  useEffect(() => {
    const syncPage = () => setPage(getPageFromHash());
    window.addEventListener("hashchange", syncPage);
    return () => window.removeEventListener("hashchange", syncPage);
  }, []);

  function navigatePage(nextPage: AppPage) {
    if (nextPage === "workers" && user?.role !== "admin") return;
    window.location.hash = `/${nextPage}`;
    setPage(nextPage);
  }

  const loadJobs = useCallback(async () => {
    setJobsLoading(true);
    setJobsError("");
    try {
      const response = await fetch("/api/v1/jobs");
      if (!response.ok) throw new Error(await responseError(response));
      setJobs(await response.json() as Job[]);
    } catch (error) {
      setJobsError(error instanceof Error ? error.message : "Could not load jobs.");
    } finally {
      setJobsLoading(false);
    }
  }, []);

  const loadWorkers = useCallback(async () => {
    try {
      const response = await fetch("/api/v1/workers");
      if (!response.ok) throw new Error(await responseError(response));
      setWorkers(await response.json() as Worker[]);
      setWorkersError("");
    } catch (error) {
      setWorkersError(error instanceof Error ? error.message : "Could not load workers.");
    } finally {
      setWorkersLoading(false);
    }
  }, []);

  useEffect(() => {
    let active = true;
    async function loadHealth() {
      try {
        const response = await fetch("/api/health");
        if (!response.ok) throw new Error("Backend returned an error.");
        const data = await response.json() as HealthResponse;
        if (active) {
          setHealth(data);
          setHealthError("");
        }
      } catch {
        if (active) {
          setHealth(null);
          setHealthError("Backend unavailable. Start the Go API and its dependencies.");
        }
      }
    }
    void loadHealth();
    if (user) void loadJobs();
    return () => { active = false; };
  }, [loadJobs, user]);

  useEffect(() => {
    if (!user || user.role !== "admin") return;
    void loadWorkers();
    const interval = window.setInterval(() => void loadWorkers(), 5_000);
    return () => window.clearInterval(interval);
  }, [loadWorkers, user]);

  useEffect(() => {
    let active = true;
    void fetch("/api/auth/me", { credentials: "include" })
      .then(async (response) => {
        if (response.ok && active) setUser(await response.json() as AuthUser);
      })
      .catch(() => {})
      .finally(() => { if (active) setAuthLoading(false); });
    return () => { active = false; };
  }, []);

  async function handleAuthSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setAuthSubmitting(true);
    setAuthError("");
    try {
      const response = await fetch(`/api/auth/${authMode}`, {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ email: authEmail, password: authPassword }),
      });
      if (!response.ok) throw new Error(await responseError(response));
      setUser(await response.json() as AuthUser);
      setAuthPassword("");
    } catch (error) {
      setAuthError(error instanceof Error ? error.message : "Could not sign in.");
    } finally {
      setAuthSubmitting(false);
    }
  }

  async function logout() {
    await fetch("/api/auth/logout", { method: "POST", credentials: "include" });
    setUser(null);
    setJobs([]);
    setWorkers([]);
    setAuthMode("login");
  }

  function clearForm() {
    setEditingJobId(null);
    setName("");
    setDescription("");
    setScheduleType("one_time");
    setIntervalMinutes("5");
    setRunAt(toLocalDateTime());
    setPayloadText('{"type":"log","message":"Job ran"}');
    setMaxAttempts("3");
    setFormError("");
  }

  function beginEdit(job: Job) {
    setEditingJobId(job.id);
    setName(job.name);
    setDescription(job.description);
    setScheduleType(job.schedule_type);
    setIntervalMinutes(String(Math.max(1, Math.round((job.interval_seconds ?? 300) / 60))));
    setRunAt(toLocalDateTime(job.run_at));
    setPayloadText(JSON.stringify(job.payload ?? {}, null, 2));
    setMaxAttempts(String(job.max_attempts));
    setFormError("");
    setSuccessMessage("");
    navigatePage("create");
  }

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setFormError("");
    setSuccessMessage("");

    let payload: unknown;
    try {
      payload = JSON.parse(payloadText);
    } catch {
      setFormError("Payload must be valid JSON.");
      return;
    }

    setSubmitting(true);
    try {
      const body: Record<string, unknown> = {
        name: name.trim(),
        description: description.trim(),
        schedule_type: scheduleType,
        payload,
        max_attempts: Number(maxAttempts),
      };
      if (runAt) body.run_at = new Date(runAt).toISOString();
      if (scheduleType === "recurring") body.interval_seconds = Number(intervalMinutes) * 60;

      const response = await fetch(
        editingJobId ? `/api/v1/jobs/${editingJobId}` : "/api/v1/jobs",
        {
          method: editingJobId ? "PATCH" : "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(body),
        },
      );
      if (!response.ok) throw new Error(await responseError(response));
      const wasEditing = Boolean(editingJobId);
      clearForm();
      setSuccessMessage(wasEditing ? "Job updated." : "Job created and queued for its scheduled time.");
      await loadJobs();
      navigatePage("jobs");
    } catch (error) {
      setFormError(error instanceof Error ? error.message : "Could not save the job.");
    } finally {
      setSubmitting(false);
    }
  }

  async function deleteJob(job: Job) {
    if (!window.confirm(`Delete "${job.name}" and its execution history?`)) return;
    setJobsError("");
    try {
      const response = await fetch(`/api/v1/jobs/${job.id}`, { method: "DELETE" });
      if (!response.ok) throw new Error(await responseError(response));
      setJobs((current) => current.filter((item) => item.id !== job.id));
      setRunsByJob((current) => {
        const next = { ...current };
        delete next[job.id];
        return next;
      });
      if (editingJobId === job.id) clearForm();
    } catch (error) {
      setJobsError(error instanceof Error ? error.message : "Could not delete the job.");
    }
  }

  async function toggleHistory(jobId: string) {
    if (expandedHistory === jobId) {
      setExpandedHistory(null);
      setHistoryError("");
      return;
    }
    setExpandedHistory(jobId);
    setHistoryError("");
    if (runsByJob[jobId]) return;
    setHistoryLoading(jobId);
    try {
      const response = await fetch(`/api/v1/jobs/${jobId}/runs`);
      if (!response.ok) throw new Error(await responseError(response));
      const runs = await response.json() as JobRun[];
      setRunsByJob((current) => ({ ...current, [jobId]: runs }));
    } catch (error) {
      setHistoryError(error instanceof Error ? error.message : "Could not load execution history.");
    } finally {
      setHistoryLoading(null);
    }
  }

  if (authLoading) return <main className="app auth-shell"><div className="panel auth-panel"><p className="eyebrow">ORBIT SCHEDULER</p><h1>Checking your session…</h1></div></main>;

  if (!user) return (
    <main className="app auth-shell">
      <section className="panel auth-panel">
        <a className="brand auth-brand" href="/" aria-label="Orbit Scheduler home"><span className="brand-mark" aria-hidden="true">O</span><span><strong>Orbit Scheduler</strong><small>Distributed job orchestration</small></span></a>
        <p className="eyebrow">{authMode === "login" ? "WELCOME BACK" : "CREATE AN ACCOUNT"}</p>
        <h1>{authMode === "login" ? "Sign in to your workspace" : "Join Orbit Scheduler"}</h1>
        <p className="welcome-copy">{authMode === "register" ? "The first account gets the admin role. New accounts are members." : "Your jobs are private to your account."}</p>
        <form className="job-form auth-form" onSubmit={handleAuthSubmit}>
          <label htmlFor="auth-email">Email</label>
          <input id="auth-email" type="email" autoComplete="email" value={authEmail} onChange={(event) => setAuthEmail(event.target.value)} required maxLength={254} />
          <label htmlFor="auth-password">Password</label>
          <input id="auth-password" type="password" autoComplete={authMode === "login" ? "current-password" : "new-password"} value={authPassword} onChange={(event) => setAuthPassword(event.target.value)} required minLength={authMode === "register" ? 10 : undefined} maxLength={72} />
          {authError && <p className="form-message error-message" role="alert">{authError}</p>}
          <button className="primary-button" type="submit" disabled={authSubmitting}>{authSubmitting ? "Please wait…" : authMode === "login" ? "Sign in" : "Create account"}</button>
        </form>
        <button className="text-button auth-switch" type="button" onClick={() => { setAuthMode(authMode === "login" ? "register" : "login"); setAuthError(""); }}>
          {authMode === "login" ? "Need an account? Register" : "Already registered? Sign in"}
        </button>
      </section>
    </main>
  );

  return (
    <main className="app">
      <header className="topbar">
        <a className="brand" href="/" aria-label="Orbit Scheduler home">
          <span className="brand-mark" aria-hidden="true">O</span>
          <span><strong>Orbit Scheduler</strong><small>Distributed job orchestration</small></span>
        </a>
        <div className="topbar-actions"><span className="environment"><span className="environment-dot" />{user.role.toUpperCase()}</span><button className="secondary-button" type="button" onClick={() => void logout()}>Sign out</button></div>
      </header>

      <nav className="page-nav" aria-label="Main navigation">
        {(["overview", "jobs", "create", "workflows", ...(user.role === "admin" ? ["workers"] : [])] as AppPage[]).map((item) => <button key={item} type="button" className={page === item ? "page-nav-link active" : "page-nav-link"} onClick={() => { if (item === "create") { clearForm(); setSuccessMessage(""); } navigatePage(item); }}>
          {item === "create" ? "+ New job" : item === "overview" ? "Overview" : item === "jobs" ? "Jobs" : item === "workflows" ? "Workflows" : "Workers"}
        </button>)}
      </nav>

      {page === "overview" && <section className="welcome">
        <div>
          <p className="eyebrow">SCHEDULER OVERVIEW</p>
          <h1>Your scheduler at a glance.</h1>
          <p className="welcome-copy">Create, schedule, and review background work.</p>
        </div>
        <div className="connection-card">
          <span className={"connection-indicator" + (health ? " is-up" : "")} />
          <div><span className="connection-label">API connection</span><strong>{health ? health.status : healthError || "Checking…"}</strong></div>
          {health && <span className="connection-service">{health.service}</span>}
        </div>
      </section>}

      {page !== "overview" && <section className="page-title"><p className="eyebrow">ORBIT SCHEDULER</p><h1>{page === "jobs" ? "Jobs" : page === "create" ? (editingJobId ? "Edit job" : "Create a job") : page === "workflows" ? "Workflows" : "Workers"}</h1><p>{page === "jobs" ? "Review status, schedules, and execution history." : page === "create" ? "Define the task and when it should run." : page === "workflows" ? "Set prerequisites and control job order." : "Monitor worker health and current activity."}</p></section>}

      {page === "overview" && <section className="overview-grid" aria-label="Scheduler summary">
        <article className="overview-card"><span>Total jobs</span><strong>{jobs.length}</strong><small>Across one-time and recurring schedules</small></article>
        <article className="overview-card"><span>Running</span><strong>{jobs.filter((job) => job.status === "running").length}</strong><small>Currently executing</small></article>
        <article className="overview-card"><span>Waiting</span><strong>{jobs.filter((job) => job.status === "pending" || job.status === "queued").length}</strong><small>Pending or queued jobs</small></article>
        <article className="overview-card"><span>Failed</span><strong>{jobs.filter((job) => job.status === "failed").length}</strong><small>Jobs needing attention</small></article>
      </section>}

      {page === "workers" && user.role === "admin" && <section className="panel workers-panel" aria-label="Worker monitoring">
        <div className="panel-heading workers-heading">
          <div><p className="eyebrow">LIVE WORKER POOL</p><h2>Workers <span className="job-count">{workers.length}</span></h2></div>
          <button className="secondary-button" type="button" onClick={() => void loadWorkers()} disabled={workersLoading}><span aria-hidden="true">↻</span>{workersLoading ? "Loading…" : "Refresh"}</button>
        </div>
        {workersError ? <p className="workers-error" role="alert">{workersError}</p> : workers.length === 0 ?
          <p className="workers-empty">{workersLoading ? "Loading worker status…" : "No workers have reported yet. Start the Go API to see its worker pool."}</p> :
          <div className="worker-list" aria-live="polite">{workers.map((worker) => <article className="worker-card" key={worker.worker_id}>
            <div className="worker-card-heading"><strong>{worker.worker_id}</strong><span className={`status-badge status-${worker.status}`}>{worker.status}</span></div>
            <p>{worker.hostname} · PID {worker.process_id}</p>
            {worker.current_job_id && <p className="worker-job">Job <code>{worker.current_job_id}</code></p>}
            <small>Last seen {formatDate(worker.last_seen_at)}</small>
          </article>)}</div>}
      </section>}

      {page === "workflows" && <WorkflowPage jobs={jobs} />}

      {(page === "create" || page === "jobs") && <section className="workspace single-page" aria-label={page === "create" ? "Create or edit a job" : "Job list"}>
        {page === "create" && <section className="panel create-panel">
          <div className="panel-heading">
            <div>
              <p className="eyebrow">{editingJobId ? "EDIT JOB" : "NEW JOB"}</p>
              <h2>{editingJobId ? "Update a job" : "Create a job"}</h2>
            </div>
            <span className="heading-icon" aria-hidden="true">{editingJobId ? "✎" : "+"}</span>
          </div>

          <form className="job-form" onSubmit={handleSubmit}>
            <label htmlFor="job-name">Job name</label>
            <input id="job-name" value={name} onChange={(event) => setName(event.target.value)} placeholder="e.g. daily-report" maxLength={150} required />

            <label htmlFor="job-description">Description <span>Optional</span></label>
            <textarea id="job-description" value={description} onChange={(event) => setDescription(event.target.value)} placeholder="What should this job do?" rows={2} />

            <label htmlFor="schedule-type">Schedule</label>
            <select id="schedule-type" value={scheduleType} onChange={(event) => setScheduleType(event.target.value)}>
              <option value="one_time">One time</option>
              <option value="recurring">Repeat at an interval</option>
            </select>

            {scheduleType === "recurring" && <>
              <label htmlFor="interval-minutes">Repeat every (minutes)</label>
              <input id="interval-minutes" type="number" min={1} max={43200} step={1} value={intervalMinutes} onChange={(event) => setIntervalMinutes(event.target.value)} required />
            </>}

            <label htmlFor="run-at">{scheduleType === "recurring" ? "First run" : "Run at"}</label>
            <input id="run-at" type="datetime-local" value={runAt} onChange={(event) => setRunAt(event.target.value)} />

            <label htmlFor="job-payload">Task payload <span>JSON · log, sum, or delay</span></label>
            <textarea id="job-payload" className="payload-input" value={payloadText} onChange={(event) => setPayloadText(event.target.value)} rows={4} spellCheck={false} required />
            <p className="payload-help">Examples: <code>{'{"type":"log","message":"hello"}'}</code>, <code>{'{"type":"sum","values":[2,3,5]}'}</code>, or <code>{'{"type":"delay","seconds":5}'}</code>.</p>

            <label htmlFor="max-attempts">Maximum attempts</label>
            <input id="max-attempts" type="number" min={1} max={10} step={1} value={maxAttempts} onChange={(event) => setMaxAttempts(event.target.value)} required />

            {formError && <p className="form-message error-message" role="alert">{formError}</p>}
            {successMessage && <p className="form-message success-message" role="status">{successMessage}</p>}

            <div className="form-actions">
              <button className="primary-button" type="submit" disabled={submitting}>
                {submitting ? "Saving…" : editingJobId ? "Save changes" : "Create job"}
              </button>
              {editingJobId && <button className="secondary-button" type="button" onClick={clearForm} disabled={submitting}>Cancel</button>}
            </div>
          </form>
        </section>}

        {page === "jobs" && <section className="panel jobs-panel">
          <div className="panel-heading jobs-heading">
            <div><p className="eyebrow">POSTGRESQL + REDIS WORKERS</p><h2>Your jobs <span className="job-count">{jobs.length}</span></h2></div>
            <button className="secondary-button" type="button" onClick={() => void loadJobs()} disabled={jobsLoading}>
              <span aria-hidden="true">↻</span>{jobsLoading ? "Loading…" : "Refresh"}
            </button>
          </div>
          {successMessage && <p className="form-message success-message" role="status">{successMessage}</p>}

          {jobsError ? (
            <div className="empty-state error-state" role="alert"><strong>Couldn’t load jobs</strong><p>{jobsError}</p><button className="secondary-button" type="button" onClick={() => void loadJobs()}>Try again</button></div>
          ) : jobsLoading && jobs.length === 0 ? (
            <div className="empty-state"><span className="empty-orbit" aria-hidden="true">◌</span><p>Loading jobs from the API…</p></div>
          ) : jobs.length === 0 ? (
            <div className="empty-state"><span className="empty-orbit" aria-hidden="true">◌</span><strong>No jobs yet</strong><p>Create your first scheduled job.</p><button className="primary-button" type="button" onClick={() => navigatePage("create")}>Create a job</button></div>
          ) : (
            <div className="job-list" aria-live="polite">
              {jobs.map((job) => {
                const isActive = job.status === "running" || job.status === "queued";
                const isRecurring = job.schedule_type === "recurring";
                return <article className="job-item" key={job.id}>
                  <div className="job-main">
                    <div className="job-title-row">
                      <h3>{job.name}</h3>
                      <span className={"status-badge status-" + job.status.toLowerCase()}>{job.status}</span>
                    </div>
                    <p className="job-description">{job.description || "No description provided"}</p>
                    <div className="job-meta">
                      <span>{isRecurring ? `Every ${Math.round((job.interval_seconds ?? 300) / 60)} min` : "One time"}</span>
                      <span>{job.retry_at ? `Retry ${formatDate(job.retry_at)}` : `Next run ${formatDate(job.run_at)}`}</span>
                      <span>Attempts {job.attempts}/{job.max_attempts}</span>
                    </div>
                    {job.last_error && <p className="job-last-error">{job.last_error}</p>}
                    <code className="job-id">{job.id}</code>
                    <div className="job-actions">
                      <button className="text-button" type="button" onClick={() => beginEdit(job)} disabled={isActive}>Edit</button>
                      <button className="text-button danger-button" type="button" onClick={() => void deleteJob(job)} disabled={isActive}>Delete</button>
                      <button className="text-button" type="button" onClick={() => void toggleHistory(job.id)}>
                        {historyLoading === job.id ? "Loading history…" : expandedHistory === job.id ? "Hide history" : "Run history"}
                      </button>
                    </div>
                    {expandedHistory === job.id && <div className="run-history">
                      <strong>Recent attempts</strong>
                      {historyError ? <p className="error-message">{historyError}</p> : (runsByJob[job.id] ?? []).length === 0 ? <p>No executions recorded yet.</p> :
                        <ul>{runsByJob[job.id].map((run) => <li key={run.id}>
                          <span className={"status-badge status-" + run.status}>{run.status}</span>
                          <span>Attempt {run.attempt} · {formatDate(run.started_at)}</span>
                          {run.error && <span className="job-last-error">{run.error}</span>}
                          {run.output && <span>{run.output}</span>}
                        </li>)}</ul>}
                    </div>}
                  </div>
                </article>;
              })}
            </div>
          )}
        </section>}
      </section>}

      <footer className="footer"><span>Orbit Scheduler</span><span>Go API · PostgreSQL · Redis Streams</span></footer>
    </main>
  );
}

export default App;
