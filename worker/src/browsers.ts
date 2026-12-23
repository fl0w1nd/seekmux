// Finds where a connected browser profile lives on this machine, remembers
// it, and opens it again when the gateway's settings ask for that.
//
// Nothing here knows a browser by name: the browser is the program that holds
// the extension's connection to OpenCLI's daemon, and the profile is the
// directory in which that extension stored its OpenCLI context id. So any
// Chromium browser works, and only one seen on this machine is ever opened.

import { execFile, spawn } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { readFile, readdir } from "node:fs/promises";
import { basename, dirname, join } from "node:path";
import { promisify } from "node:util";
import { savedPath } from "./saved.ts";

const exec = promisify(execFile);

/** Whether this platform's browsers can be found and opened. */
export const supported = process.platform === "darwin" || process.platform === "win32";

/**
 * Where OpenCLI's daemon listens; OpenCLI allows no other port. Extensions up
 * to 1.0.26 connect to localhost, which may be ::1.
 */
const DAEMON = ["127.0.0.1:19825", "[::1]:19825"];

/** Where a profile lives, as saved. */
export interface Location {
  /** The browser's program: the .app on macOS, the .exe on Windows. */
  app: string;
  /** The browser's name, as it calls itself. */
  browser: string;
  /** The browser's data directory, and whether a browser was started with it as an option. */
  dataDir: string;
  customDataDir?: boolean;
  /** The profile's directory in it, and its name in the browser. */
  directory: string;
  name: string;
}

const path = join(dirname(savedPath()), "browsers.json");

/** The profiles seen on this machine, by OpenCLI context id. */
const known: Record<string, Location> = (() => {
  try {
    const data = JSON.parse(readFileSync(path, "utf8"));
    if (data && typeof data === "object" && !Array.isArray(data)) return data;
  } catch {
    // Missing or unreadable: nothing seen yet.
  }
  return {};
})();

/** Why a connected profile could not be found, by context id. */
const unfound = new Map<string, string>();
/** How often this run looked for a profile; found ones are looked up once, as the browser may have moved. */
const looked = new Map<string, number>();
const MAX_LOOKS = 5;

export function location(id: string): Location | undefined {
  return known[id];
}

export function locations(): Readonly<Record<string, Location>> {
  return known;
}

/** Why the profile cannot be opened; undefined when it can. */
export function obstacle(id: string): string | undefined {
  if (!supported) return "this system is not supported";
  const at = known[id];
  if (!at) return unfound.get(id) ?? "the profile has not been found on this machine yet";
  if (!existsSync(at.app)) return `${at.browser} is no longer at ${at.app}`;
  // Chromium creates a profile it is asked for and does not have.
  if (!existsSync(join(at.dataDir, at.directory))) return `the profile is no longer at ${join(at.dataDir, at.directory)}`;
  return undefined;
}

/** How long locate is waited for: macOS asks the user before it lets the worker read a browser's data. */
const LOOK_TIMEOUT = 5000;
let looking: Promise<void> | undefined;

/** Finds the connected profiles this run has not found yet, and remembers them; goes on by itself when that takes long. */
export async function locate(ids: string[]): Promise<void> {
  looking ??= look(ids).finally(() => (looking = undefined));
  let timer: NodeJS.Timeout | undefined;
  const late = new Promise<void>((resolve) => (timer = setTimeout(resolve, LOOK_TIMEOUT)));
  await Promise.race([looking, late]).finally(() => clearTimeout(timer));
}

async function look(ids: string[]): Promise<void> {
  const missing = ids.filter((id) => (looked.get(id) ?? 0) < MAX_LOOKS);
  if (!supported || missing.length === 0) return;
  let changed = false;
  try {
    const browsers = process.platform === "darwin" ? await macBrowsers() : await windowsBrowsers();
    if (browsers.length === 0) {
      for (const id of missing) unfound.set(id, "no browser connected to OpenCLI was found on this machine");
      return;
    }
    const names = [...new Set(browsers.map((b) => b.name))].join(", ");
    // Seen only when reading takes long.
    for (const id of missing) {
      unfound.set(id, `still reading ${names}'s data${process.platform === "darwin" ? ": if macOS asks on this computer whether to allow it, allow it" : ""}`);
    }
    for (const id of missing) {
      const result = await find(id, browsers);
      if (typeof result === "string") {
        looked.set(id, (looked.get(id) ?? 0) + 1);
        unfound.set(id, result);
        continue;
      }
      looked.set(id, MAX_LOOKS);
      unfound.delete(id);
      // An extension installed again has a new id: the old one is gone.
      for (const [other, at] of Object.entries(known)) {
        if (other !== id && at.dataDir === result.dataDir && at.directory === result.directory) delete known[other];
      }
      known[id] = result;
      changed = true;
    }
  } catch (err) {
    for (const id of missing) {
      looked.set(id, (looked.get(id) ?? 0) + 1);
      unfound.set(id, `could not look for the browser: ${message(err)}`);
    }
  }
  if (changed) save();
}

function save() {
  try {
    mkdirSync(dirname(path), { recursive: true, mode: 0o700 });
    writeFileSync(path, `${JSON.stringify(known, null, 2)}\n`, { mode: 0o600 });
    if (process.platform !== "win32") chmodSync(path, 0o600);
  } catch {
    // Found again the next time the profile connects.
  }
}

/** A running browser connected to the daemon, with the data directories it may use. */
interface Browser {
  app: string;
  name: string;
  dataDirs: string[];
  /** The one of them it was started with as an option. */
  customDataDir?: string;
}

/** The directory of the profile whose extension stored the id, or why it was not found. */
async function find(id: string, browsers: Browser[]): Promise<Location | string> {
  let denied: string | undefined;
  for (const b of browsers) {
    for (const dataDir of b.dataDirs) {
      let entries: string[];
      try {
        entries = await readdir(dataDir);
      } catch (err) {
        if (isDenied(err)) denied = b.name;
        continue;
      }
      for (const directory of entries) {
        const storage = join(dataDir, directory, "Local Extension Settings");
        try {
          if (!(await stores(storage, id))) continue;
        } catch (err) {
          if (isDenied(err)) denied = b.name;
          continue;
        }
        // Which of several running instances the directory belongs to does not show, but how it was opened does.
        const custom = browsers.some((o) => o.app === b.app && o.customDataDir === dataDir);
        return { app: b.app, browser: b.name, dataDir, ...(custom ? { customDataDir: true } : {}), directory, name: await profileName(dataDir, directory) };
      }
    }
  }
  if (denied) return `the worker was not allowed to read ${denied}'s data, where it finds the profile; pages are read as before while the browser is open`;
  return "the profile's directory was not found";
}

/** Whether an extension's storage below the directory holds the id. */
async function stores(storage: string, id: string): Promise<boolean> {
  for (const extension of await readdir(storage)) {
    const dir = join(storage, extension);
    for (const file of await readdir(dir)) {
      if (!/\.(log|ldb)$/.test(file)) continue;
      // The browser may be rewriting these files.
      try {
        if ((await readFile(join(dir, file))).includes(id)) return true;
      } catch (err) {
        if (isDenied(err)) throw err;
      }
    }
  }
  return false;
}

function isDenied(err: unknown): boolean {
  const code = (err as NodeJS.ErrnoException)?.code;
  return code === "EPERM" || code === "EACCES";
}

/** The name the browser shows for a profile, else its directory's. */
async function profileName(dataDir: string, directory: string): Promise<string> {
  try {
    const name = JSON.parse(await readFile(join(dataDir, "Local State"), "utf8"))?.profile?.info_cache?.[directory]?.name;
    if (typeof name === "string" && name.trim()) return name.trim();
  } catch {
    // Its directory will do.
  }
  return directory;
}

interface Process {
  pid: number;
  parent: number;
  command: string;
  exe?: string;
  name?: string;
}

/** The value of an option in a command line, quoted as on Windows or up to the next option. */
function option(command: string, name: string): string | undefined {
  const quoted = new RegExp(`"--${name}=([^"]+)"|--${name}="([^"]+)"`).exec(command);
  if (quoted) return quoted[1] ?? quoted[2];
  return new RegExp(`(?:^|\\s)--${name}=(.+?)(?=\\s+--?[a-z]|\\s+\\/prefetch|$)`, "i").exec(command)?.[1]?.trim();
}

/**
 * The data directories a browser may use: the one it was started with, and
 * that of its crash handler, whose database is in the data directory. Which
 * one it is shows in find, by the id.
 */
function dataDirs(browser: Process, handlers: Process[]): Pick<Browser, "dataDirs" | "customDataDir"> {
  const custom = option(browser.command, "user-data-dir");
  const dirs = handlers.map((p) => option(p.command, "database")).filter((d) => d !== undefined);
  return { dataDirs: [...new Set([...(custom ? [custom] : []), ...dirs.map((d) => dirname(d))])], ...(custom ? { customDataDir: custom } : {}) };
}

/** The connection is held by the browser's network process, or by the browser itself. */
function roots(pids: number[], processes: Process[]): Process[] {
  const byPID = new Map(processes.map((p) => [p.pid, p]));
  const out = new Map<number, Process>();
  for (const pid of pids) {
    let p = byPID.get(pid);
    if (p && / "?--type=/.test(p.command)) p = byPID.get(p.parent);
    if (p) out.set(p.pid, p);
  }
  return [...out.values()];
}

async function macBrowsers(): Promise<Browser[]> {
  // lsof exits with 1 when any of the addresses matches nothing, and still prints the others.
  const lsof = await exec("/usr/sbin/lsof", ["-nP", "-t", ...DAEMON.map((d) => `-iTCP@${d}`), "-sTCP:ESTABLISHED"]).catch((err) => ({ stdout: String(err.stdout ?? "") }));
  const pids = lsof.stdout.split("\n").map(Number).filter(Boolean);
  if (pids.length === 0) return [];
  const ps = await exec("/bin/ps", ["-axww", "-o", "pid=,ppid=,command="], { maxBuffer: 64 << 20 });
  const processes = ps.stdout.split("\n").flatMap((line): Process[] => {
    const m = /^\s*(\d+)\s+(\d+)\s+(.*)$/.exec(line);
    return m ? [{ pid: Number(m[1]), parent: Number(m[2]), command: m[3] }] : [];
  });
  return roots(pids, processes).flatMap((p): Browser[] => {
    const app = /^(\/.+?\.app)\/Contents\/MacOS\//.exec(p.command)?.[1];
    if (!app) return [];
    const handlers = processes.filter((h) => h.command.startsWith(`${app}/`) && h.command.includes("crashpad_handler"));
    return [{ app, name: basename(app, ".app"), ...dataDirs(p, handlers) }];
  });
}

async function windowsBrowsers(): Promise<Browser[]> {
  const netstat = await exec("netstat.exe", ["-ano"], { windowsHide: true });
  // proto, local, remote, state, pid; the state is in the system's language, and a closed connection has pid 0.
  const pids = netstat.stdout.split("\n").flatMap((line) => {
    const f = line.trim().split(/\s+/);
    return f[0] === "TCP" && DAEMON.includes(f[2]) && Number(f[4]) ? [Number(f[4])] : [];
  });
  if (pids.length === 0) return [];
  const { stdout } = await powershell(
    `$all = Get-CimInstance Win32_Process -Property ProcessId,ParentProcessId,ExecutablePath,CommandLine | Where-Object { $_.ExecutablePath -and $_.CommandLine }
     $pids = $env:SEEKMUX_PIDS -split ','
     $names = @{}
     $all | Where-Object { $pids -contains $_.ProcessId } | ForEach-Object { $names[$_.ExecutablePath] = (Get-Item -LiteralPath $_.ExecutablePath).VersionInfo.FileDescription }
     ConvertTo-Json -Compress @($all | Where-Object { $names.ContainsKey($_.ExecutablePath) } | ForEach-Object {
       @{ pid = $_.ProcessId; parent = $_.ParentProcessId; command = $_.CommandLine; exe = $_.ExecutablePath; name = $names[$_.ExecutablePath] }
     })`,
    { SEEKMUX_PIDS: pids.join(",") },
  );
  const processes = JSON.parse(stdout) as Process[];
  return roots(pids, processes).flatMap((p): Browser[] => {
    // The worker and OpenCLI, whose commands connect to the daemon too.
    if (!p.exe || p.exe.toLowerCase() === process.execPath.toLowerCase()) return [];
    const handlers = processes.filter((h) => h.parent === p.pid && h.command.includes("--type=crashpad-handler"));
    return [{ app: p.exe, name: p.name?.trim() || basename(p.exe, ".exe"), ...dataDirs(p, handlers) }];
  });
}

function powershell(script: string, env: NodeJS.ProcessEnv = {}) {
  const prelude = "$ProgressPreference = 'SilentlyContinue'; $ErrorActionPreference = 'Stop'; [Console]::OutputEncoding = [Text.Encoding]::UTF8\n";
  const encoded = Buffer.from(prelude + script, "utf16le").toString("base64");
  return exec("powershell.exe", ["-NoProfile", "-NonInteractive", "-EncodedCommand", encoded], {
    env: { ...process.env, ...env },
    windowsHide: true,
    maxBuffer: 64 << 20,
  });
}

/**
 * Opens a profile and waits until connected says it is there. The first try
 * opens no window. On Windows some browsers, Chrome among them, then end at
 * once unless they were running already; those get a minimized window.
 */
export async function open(at: Location, connected: () => Promise<boolean>, deadline: number): Promise<boolean> {
  const profile = [...(at.customDataDir ? [`--user-data-dir=${at.dataDir}`] : []), `--profile-directory=${at.directory}`];
  const quiet = [...profile, "--no-startup-window"];
  if (process.platform === "darwin") {
    // Through open, so that the browser is not the terminal's child; -n
    // passes the arguments on to a browser that is running.
    const launch = () => exec("/usr/bin/open", ["-g", "-n", "-a", at.app, "--args", ...quiet]);
    await launch();
    if (await until(connected, Math.min(deadline, Date.now() + 3000))) return true;
    if (Date.now() >= deadline) return false;
    // Some browsers, ego lite among them, start without the profile and open it when asked again.
    await launch();
    return until(connected, deadline);
  }
  await new Promise<void>((resolve, reject) => {
    const child = spawn(at.app, quiet, { detached: true, stdio: "ignore" });
    child.on("error", reject);
    child.on("spawn", () => {
      child.unref();
      resolve();
    });
  });
  if (await until(connected, Math.min(deadline, Date.now() + 4000))) return true;
  if (Date.now() >= deadline) return false;
  const args = [...profile, "about:blank"].map((a) => `"${a}"`).join(" ");
  await powershell("Start-Process -FilePath $env:SEEKMUX_APP -ArgumentList $env:SEEKMUX_ARGS -WindowStyle Minimized", { SEEKMUX_APP: at.app, SEEKMUX_ARGS: args });
  return until(connected, deadline);
}

async function until(done: () => Promise<boolean>, deadline: number): Promise<boolean> {
  for (;;) {
    if (await done()) return true;
    if (Date.now() >= deadline) return false;
    await new Promise((resolve) => setTimeout(resolve, 200));
  }
}

export function message(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}
