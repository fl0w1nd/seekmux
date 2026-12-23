// Runs OpenCLI as a child process and turns what it prints into pages,
// states and errors. OpenCLI is a dependency of this package, so the version
// it runs is the one this package was tested with.

import { spawn } from "node:child_process";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { locate, location, locations, message, obstacle, open } from "./browsers.ts";
import { FetchError, type ErrorCode, type Profile, type State } from "./protocol.ts";

const main = fileURLToPath(import.meta.resolve("@jackwener/opencli"));

/** The version of OpenCLI this worker runs. */
export const openCLIVersion: string = (() => {
  try {
    const pkg = JSON.parse(readFileSync(new URL("../../package.json", import.meta.resolve("@jackwener/opencli")), "utf8"));
    return String(pkg.version);
  } catch {
    return "";
  }
})();

/** What OpenCLI prints on failure, and on success with -f json. */
interface Envelope {
  ok: boolean;
  data?: unknown;
  error?: { code?: string; message?: string; help?: string; exitCode?: number };
}

interface RunOptions {
  timeoutMs: number;
  /** How long OpenCLI waits for the browser to connect, when not its own 45 seconds. */
  connectTimeoutMs?: number;
  signal?: AbortSignal;
  /** The browser profile, by context id; empty leaves it to OpenCLI. */
  profile?: string;
  /**
   * A built-in command such as doctor or profile list: its failure is taken
   * as it is, without reading the profiles again (which would run itself).
   */
  builtin?: boolean;
}

interface Output {
  stdout: string;
  stderr: string;
  code: number | null;
}

/** Thrown when the caller canceled the fetch; nothing is reported for it. */
export class Canceled extends Error {}

function run(args: string[], opts: RunOptions): Promise<Output> {
  return new Promise((resolve, reject) => {
    if (opts.signal?.aborted) return reject(new Canceled("canceled"));
    const env: NodeJS.ProcessEnv = {
      ...process.env,
      // OpenCLI gives up on a browser step after this many seconds.
      OPENCLI_BROWSER_COMMAND_TIMEOUT: String(Math.max(5, Math.floor(opts.timeoutMs / 1000))),
      // Close the tab a read opened, so tabs do not pile up in the user's browser.
      OPENCLI_CLOSE_OWNED_TAB: "1",
    };
    if (opts.profile) env.OPENCLI_PROFILE = opts.profile;
    if (opts.connectTimeoutMs) env.OPENCLI_BROWSER_CONNECT_TIMEOUT = String(Math.ceil(opts.connectTimeoutMs / 1000));
    const child = spawn(process.execPath, [main, ...args], { env, stdio: ["ignore", "pipe", "pipe"] });
    let stdout = "";
    let stderr = "";
    child.stdout.setEncoding("utf8").on("data", (chunk: string) => (stdout += chunk));
    child.stderr.setEncoding("utf8").on("data", (chunk: string) => (stderr += chunk));

    // A canceled read is left to finish: OpenCLI closes the tab it opened
    // and releases its hold on the site only when the command ends, and has
    // no signal handler to do it when killed. The slot stays taken until
    // then. Killing is kept for the deadline, after which OpenCLI reclaims
    // the hold by itself (within 45s).
    let ended: "timeout" | "canceled" | undefined;
    const timer = setTimeout(() => {
      ended ??= "timeout";
      child.kill("SIGTERM");
      setTimeout(() => child.kill("SIGKILL"), 2000).unref();
    }, opts.timeoutMs);
    const onAbort = () => {
      ended ??= "canceled";
    };
    opts.signal?.addEventListener("abort", onAbort, { once: true });

    child.on("error", (err) => {
      clearTimeout(timer);
      opts.signal?.removeEventListener("abort", onAbort);
      reject(new FetchError("internal", `could not start OpenCLI: ${err.message}`));
    });
    child.on("close", (code) => {
      clearTimeout(timer);
      opts.signal?.removeEventListener("abort", onAbort);
      if (ended === "canceled") return reject(new Canceled("canceled"));
      if (ended === "timeout") return reject(new FetchError("timeout", `OpenCLI did not finish within ${Math.round(opts.timeoutMs / 1000)}s`));
      resolve({ stdout, stderr, code });
    });
  });
}

/** Finds the JSON envelope OpenCLI printed, on either stream. */
function envelope(out: Output): Envelope | undefined {
  for (const text of [out.stdout, out.stderr]) {
    const start = text.indexOf("{");
    if (start < 0) continue;
    try {
      const parsed = JSON.parse(text.slice(start)) as Envelope;
      if (typeof parsed === "object" && parsed && "ok" in parsed) return parsed;
    } catch {
      // Not JSON, or not only JSON: try the other stream.
    }
  }
  return undefined;
}

/** Maps an OpenCLI failure to the code the gateway acts on. */
function failure(out: Output): FetchError {
  const env = envelope(out);
  const code = env?.error?.code ?? "";
  // OpenCLI also reports a bare HTTP 403 from the site as AUTH_REQUIRED,
  // guessing that a login is missing; a site's own blocking answers 403 to
  // a signed-in profile just as well.
  if (code === "AUTH_REQUIRED" && /\bHTTP 403\b/.test(env?.error?.message ?? "")) {
    return new FetchError("blocked", `the site refused the request with HTTP 403, which does not show that the browser profile is signed out: ${env?.error?.message}`, 403);
  }
  const message = [env?.error?.message, env?.error?.help].filter(Boolean).join(" — ") || lastLine(out.stderr) || `OpenCLI exited with ${out.code}`;
  const map: Record<string, ErrorCode> = {
    AUTH_REQUIRED: "login_required",
    // An HTML page where JSON was expected: a login wall, a rate limit or a
    // WAF challenge, OpenCLI cannot tell which. The message says as much.
    LOGIN_WALL: "blocked",
    // The site's own security filter, or its rate limit.
    SECURITY_BLOCK: "blocked",
    RATE_LIMITED: "blocked",
    EMPTY_RESULT: "empty",
    TIMEOUT: "timeout",
    SESSION_BUSY: "busy",
    BROWSER_CONNECT: "browser_unavailable",
  };
  return new FetchError(map[code] ?? "failed", message);
}

/**
 * Says what is wrong with the profile choice, by OpenCLI's own rule: a
 * chosen profile must be connected; without one, the default is used, else
 * the only connected profile. It mirrors State.Route on the gateway.
 */
export function profileProblem(profiles: Profile[], chosen?: string): FetchError | undefined {
  const connected = profiles.filter((p) => p.connected);
  if (chosen) {
    if (!profiles.some((p) => p.id === chosen)) return new FetchError("profile_missing", `OpenCLI on the worker does not know the browser profile "${chosen}"`);
    if (!connected.some((p) => p.id === chosen)) return new FetchError("browser_unavailable", `the browser profile "${chosen}" is not open on the worker`);
    return undefined;
  }
  if (connected.length > 1 && !connected.some((p) => p.default)) {
    return new FetchError("profile_missing", `${connected.length} browser profiles are connected and none is chosen: choose one for OpenCLI in the console`);
  }
  if (connected.length === 0) return new FetchError("browser_unavailable", "no browser profile is connected to OpenCLI on the worker");
  return undefined;
}

/**
 * Turns a failed run into its error. When OpenCLI could not reach the
 * browser, the profiles are read again and judged by profileProblem, rather
 * than by the wording of OpenCLI's message.
 */
async function failed(out: Output, opts: RunOptions): Promise<FetchError> {
  const err = failure(out);
  if (err.code !== "browser_unavailable" || opts.builtin) return err;
  const profiles = await listProfiles().catch(() => undefined);
  return (profiles && profileProblem(profiles, opts.profile)) ?? err;
}

function lastLine(text: string): string {
  const lines = text.trim().split("\n");
  return lines[lines.length - 1]?.trim() ?? "";
}

/**
 * Runs an OpenCLI command and returns the data of the JSON it prints. Site
 * commands are asked for JSON; built-in ones such as doctor print only JSON
 * and refuse the flag, and a command whose arguments end in "--" places the
 * flag itself (format: false).
 */
export async function json(args: string[], opts: RunOptions, format = true): Promise<unknown> {
  const out = await run(format ? [...args, "-f", "json"] : args, opts);
  const env = envelope(out);
  if (out.code !== 0 || !env?.ok) throw await failed(out, opts);
  return env.data;
}

/** Runs an OpenCLI command that prints its result as it is. */
export async function text(args: string[], opts: RunOptions): Promise<string> {
  const out = await run(args, opts);
  if (out.code !== 0) throw await failed(out, opts);
  return out.stdout;
}

interface Doctor {
  extensionConnected?: boolean;
  connectivity?: { ok?: boolean; error?: string };
  issues?: string[];
}

interface ProfileList {
  daemonRunning?: boolean;
  profiles?: ListedProfile[];
}

interface ListedProfile {
  contextId: string;
  alias?: string;
  default?: boolean;
  connected?: boolean;
}

async function profileList(): Promise<ProfileList> {
  return (await json(["profile", "list"], { timeoutMs: 30_000, builtin: true }, false)) as ProfileList;
}

/**
 * The browser profiles OpenCLI knows (connected ones, and those it has an
 * alias or default for), and those seen on this machine before.
 */
async function listProfiles(): Promise<Profile[]> {
  return describe(await profileList());
}

function describe(list: ProfileList): Profile[] {
  const listed = list.profiles ?? [];
  const seen = Object.keys(locations()).filter((id) => !listed.some((p) => p.contextId === id));
  return [...listed, ...seen.map((contextId): ListedProfile => ({ contextId }))].map((p) => {
    const at = location(p.contextId);
    const problem = startProblem(p.contextId);
    return {
      id: p.contextId,
      ...(p.alias ? { alias: p.alias } : {}),
      ...(at ? { browser: at.browser, name: at.name } : {}),
      ...(p.default ? { default: true } : {}),
      connected: Boolean(p.connected),
      ...(problem ? { start_problem: problem } : { startable: true }),
    };
  });
}

async function isConnected(profile: string): Promise<boolean> {
  const connected = ((await profileList()).profiles ?? []).some((p) => p.contextId === profile && p.connected);
  if (connected) failures.delete(profile);
  return connected;
}

/** How long opening a profile may take, and how long one that failed is left alone. */
const OPEN_TIMEOUT = 20_000;
const OPEN_RETRY = 5 * 60_000;

const opening = new Map<string, Promise<void>>();
const failures = new Map<string, { at: number; problem: string }>();

/** Why the worker cannot open the profile now; undefined when it can. */
function startProblem(profile: string): string | undefined {
  const failure = failures.get(profile);
  if (failure && Date.now() - failure.at < OPEN_RETRY) return failure.problem;
  return obstacle(profile);
}

/** Lets a profile that failed to open be tried again at once. */
export function forgetFailures(): void {
  failures.clear();
}

/** Opens the profile when it is not connected, once for all who ask at the same time. */
export async function ensureOpen(profile: string, timeoutMs: number, log: (line: string) => void, signal?: AbortSignal): Promise<void> {
  if (await isConnected(profile)) return;
  if (signal?.aborted) throw new Canceled("canceled");
  let started = opening.get(profile);
  if (!started) {
    started = openProfile(profile, log).finally(() => opening.delete(profile));
    opening.set(profile, started);
  }
  let timer: NodeJS.Timeout | undefined;
  const late = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new FetchError("browser_unavailable", "the browser was still being opened when the time was up")), timeoutMs);
    signal?.addEventListener("abort", () => reject(new Canceled("canceled")), { once: true });
  });
  await Promise.race([started, late]).finally(() => clearTimeout(timer));
}

async function openProfile(profile: string, log: (line: string) => void): Promise<void> {
  const problem = startProblem(profile);
  const at = location(profile);
  if (problem || !at) throw new FetchError("browser_unavailable", `the browser profile "${profile}" is closed and cannot be opened: ${problem}`);
  const label = `${at.browser} · ${at.name}`;
  log(`opening ${label}`);
  let failed: string | undefined;
  try {
    if (!(await open(at, () => isConnected(profile), Date.now() + OPEN_TIMEOUT))) {
      failed = `${label} was opened, but its OpenCLI extension did not connect within ${OPEN_TIMEOUT / 1000}s`;
    }
  } catch (err) {
    failed = `${label} could not be opened: ${message(err)}`;
  }
  if (failed) {
    failures.set(profile, { at: Date.now(), problem: failed });
    throw new FetchError("browser_unavailable", failed);
  }
}

/**
 * When this worker started OpenCLI's daemon, if it did. An extension that was
 * running before looks for the daemon every 30 seconds.
 */
let daemonStarted: number | undefined;

/** Waits until an extension that is running already had the time to find the daemon. */
export async function settle(profile: string): Promise<void> {
  while (daemonStarted && Date.now() - daemonStarted < 35_000) {
    if (await isConnected(profile)) return;
    await new Promise((resolve) => setTimeout(resolve, 1000));
  }
}

/**
 * Asks OpenCLI whether it reaches a browser, and which profiles it knows.
 *
 * The worker is ready while a browser profile is connected. Which profile a
 * read uses is the gateway's choice, sent with each fetch, so readiness does
 * not follow doctor's verdict: doctor judges by OpenCLI's local default and
 * reports several connected profiles without one as not connected.
 */
export async function readState(): Promise<State> {
  let doctorProblem: string | undefined;
  if (daemonStarted === undefined) {
    const running = await profileList().then((l) => l.daemonRunning, () => false);
    daemonStarted = running ? 0 : Date.now();
  }
  try {
    // doctor starts the daemon when it is not running.
    const doctor = (await json(["doctor"], { timeoutMs: 30_000, builtin: true }, false)) as Doctor;
    if (!doctor.extensionConnected || !doctor.connectivity?.ok) {
      doctorProblem = doctor.connectivity?.error ?? doctor.issues?.[0]?.split("\n")[0];
    }
  } catch (err) {
    doctorProblem = err instanceof Error ? err.message : String(err);
  }
  let profiles: Profile[] = [];
  let listProblem: string | undefined;
  try {
    const list = await profileList();
    // Before locate, which may take long: a later failure stays.
    for (const p of list.profiles ?? []) if (p.connected) failures.delete(p.contextId);
    await locate((list.profiles ?? []).filter((p) => p.connected).map((p) => p.contextId));
    profiles = describe(list);
  } catch (err) {
    listProblem = err instanceof Error ? err.message : String(err);
  }
  const ready = profiles.some((p) => p.connected);
  const problem = ready ? undefined : (doctorProblem ?? listProblem ?? "no browser profile is connected to OpenCLI");
  return { ready, ...(problem ? { problem } : {}), opencli: openCLIVersion, profiles };
}
