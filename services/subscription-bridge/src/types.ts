export type Mode = "analyze" | "implement";

export type DelegateRequest = {
  provider: "codex" | "cursor";
  task: string;
  mode: Mode;
  workspace: string;
  timeout_ms?: number;
};

export type OutputTruncation = { stdout_bytes?: number; stderr_bytes?: number };
export type TerminationReason = "output_limit" | "timeout" | "abort";

export type DelegateResult = {
  status: string;
  executor: string;
  summary: string;
  changed_files: string[];
  validation?: string;
  diff_summary?: string;
  error?: string;
  wrote?: boolean;
  write_state?: "not_started" | "unknown";
  run_id?: string;
  truncation?: OutputTruncation;
  termination_reason?: TerminationReason;
  termination_signal?: NodeJS.Signals;
};

export type Runner = {
  name: "codex" | "cursor";
  available: () => Promise<boolean>;
  run: (req: DelegateRequest, signal: AbortSignal) => Promise<DelegateResult>;
};
