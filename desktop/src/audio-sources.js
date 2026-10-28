// Per-application audio sources for screen sharing.
//
// Every platform backend honours one contract:
//   list()               -> [{ id, name, pid? }]  apps whose audio can be captured
//   start(id, onChunk)   -> stop()                 onChunk(Float32Array) receives
//                                                  interleaved stereo at 48 kHz
//
// The renderer never sees platform details: it asks for an id and receives PCM.
// Capture runs in helper processes rather than a Node addon, so there is no
// native module to rebuild for each Electron release.
"use strict";

const { spawn, execFile } = require("child_process");
const path = require("path");
const fs = require("fs");

const RATE = 48000;
const CHANNELS = 2;

// ---- test tone ---------------------------------------------------------------
// A generated sine, so the pipeline (helper -> IPC -> AudioWorklet -> WebRTC ->
// the other person's screen tile) can be proven on any machine, including one
// with no capturable apps at all.
// "tone:melody" is the same idea in a form that's pleasant to listen to in a
// live demo: a slow looping arpeggio with a soft pluck envelope.
const MELODY = [261.63, 329.63, 392.0, 493.88, 523.25, 493.88, 392.0, 329.63]; // Cmaj7 up and down
const NOTE_FRAMES = Math.round(RATE * 0.28);

function melodySample(n) {
  const i = Math.floor(n / NOTE_FRAMES);
  const t = (n % NOTE_FRAMES) / RATE;
  const f = MELODY[i % MELODY.length];
  const env = Math.exp(-t * 7) * Math.min(1, t * 400); // quick attack, gentle decay
  const g = 2 * Math.PI * f * (n / RATE);
  return 0.16 * env * (Math.sin(g) + 0.25 * Math.sin(2 * g));
}

const tone = {
  list: () => [
    { id: "tone:melody", name: "Demo music (looping arpeggio)" },
    { id: "tone:440", name: "Test tone (440 Hz)" },
  ],
  start(id, onChunk) {
    const melody = id === "tone:melody";
    const freq = Number(id.split(":")[1]) || 440;
    const frame = 480; // 10 ms
    let phase = 0;
    let sent = 0;
    const t0 = process.hrtime.bigint();
    // Generate against the wall clock rather than trusting setInterval's period,
    // which drifts and would slowly starve or flood the playback buffer.
    const timer = setInterval(() => {
      const elapsed = Number(process.hrtime.bigint() - t0) / 1e9;
      const due = Math.floor(elapsed * RATE) - sent;
      for (let n = 0; n + frame <= due; n += frame) {
        const buf = new Float32Array(frame * CHANNELS);
        for (let i = 0; i < frame; i++) {
          const s = melody ? melodySample(sent + i) : 0.25 * Math.sin(phase);
          phase += (2 * Math.PI * freq) / RATE;
          buf[i * 2] = s;
          buf[i * 2 + 1] = s;
        }
        if (phase > 2 * Math.PI) phase %= 2 * Math.PI;
        sent += frame;
        onChunk(buf);
      }
    }, 5);
    return () => clearInterval(timer);
  },
};

// ---- raw PCM from a child's stdout ------------------------------------------
// Pipe reads don't respect sample boundaries, so carry any partial float over
// to the next chunk rather than decoding a torn sample as noise.
function pcmFromChild(child, onChunk) {
  let rest = Buffer.alloc(0);
  child.stdout.on("data", (data) => {
    const all = rest.length ? Buffer.concat([rest, data]) : data;
    const usable = all.length - (all.length % (4 * CHANNELS));
    if (usable > 0) {
      // Copy into a fresh, correctly aligned ArrayBuffer for the Float32Array.
      const ab = all.buffer.slice(all.byteOffset, all.byteOffset + usable);
      onChunk(new Float32Array(ab));
    }
    rest = all.subarray(usable);
  });
  child.stderr.on("data", (d) => console.error("[app-audio]", String(d).trim()));
  return () => { try { child.kill(); } catch (_) { /* already gone */ } };
}

// ---- Windows: native helper using WASAPI process loopback ---------------------
function winHelperPath() {
  if (process.env.TB_APP_AUDIO_EXE) return process.env.TB_APP_AUDIO_EXE;
  const candidates = [
    path.join(process.resourcesPath || "", "tb-app-audio.exe"),
    path.join(__dirname, "..", "native", "win", "bin", "tb-app-audio.exe"),
  ];
  // Absolute paths only. Without resourcesPath (outside a packaged app) the
  // first candidate is the bare filename, which Windows would happily resolve
  // against the current directory — so a tb-app-audio.exe dropped in whatever
  // folder the app was launched from would be the one that runs.
  return candidates.find((p) => {
    try { return path.isAbsolute(p) && fs.statSync(p).isFile(); } catch (_) { return false; }
  });
}

function runHelper(args, timeout = 5000) {
  const exe = winHelperPath();
  if (!exe) return Promise.resolve(null);
  return new Promise((resolve) => {
    execFile(exe, args, { timeout, windowsHide: true }, (err, stdout) => resolve(err && !stdout ? null : stdout));
  });
}

const windows = {
  // Which application owns a captured window, or null.
  async resolveWindow(hwnd) {
    const out = await runHelper(["--resolve", String(hwnd)]);
    try { return out ? JSON.parse(out) : null; } catch (_) { return null; }
  },
  list() {
    const exe = winHelperPath();
    if (!exe) return Promise.resolve([]);
    return new Promise((resolve) => {
      execFile(exe, ["--list"], { timeout: 5000 }, (err, stdout) => {
        if (err) { console.error("[app-audio] list failed:", err.message); return resolve([]); }
        try {
          resolve(JSON.parse(stdout).map((a) => ({ id: `pid:${a.pid}`, name: a.name, pid: a.pid })));
        } catch (e) { console.error("[app-audio] bad list output:", e.message); resolve([]); }
      });
    });
  },
  start(id, onChunk) {
    const exe = winHelperPath();
    if (!exe) throw new Error("tb-app-audio.exe not found");
    const [kind, value] = id.split(":");
    const args = { pid: ["--capture", value], hwnd: ["--window", value], except: ["--capture-except", value] }[kind];
    if (!args) throw new Error(`unknown audio source ${id}`);
    return pcmFromChild(spawn(exe, args, { windowsHide: true }), onChunk);
  },
};

// ---- Linux: PipeWire's own tools, no compiled code ---------------------------
// Every application playing audio is its own PipeWire node (media.class
// Stream/Output/Audio), so per-app capture is just "record that node".
// Run on PipeWire 1.4 (Debian 13, X11).
const linux = {
  list() {
    return new Promise((resolve) => {
      execFile("pw-dump", [], { timeout: 5000, maxBuffer: 32 * 1024 * 1024 }, (err, stdout) => {
        if (err) return resolve([]); // no PipeWire: no app audio, not an error
        try {
          const nodes = JSON.parse(stdout).filter(
            (o) => o.type === "PipeWire:Interface:Node" &&
                   o.info?.props?.["media.class"] === "Stream/Output/Audio");
          resolve(nodes.map((n) => {
            const p = n.info.props;
            const app = p["application.name"] || p["node.name"] || `node ${n.id}`;
            const media = p["media.name"] ? ` — ${p["media.name"]}` : "";
            // `name` is for the picker, on the user's own screen. `app` is the
            // same thing minus media.name, which is a window/tab/track title
            // and so private text: it's what anything that logs may use.
            // pw-record --target takes the node's object.serial, not its id.
            // Given an id it finds no such target and records the default
            // source instead — the microphone.
            return {
              id: `pw:${p["object.serial"] ?? n.id}`, name: app + media, app,
              pid: Number(p["application.process.id"]) || undefined,
              running: n.info.state === "running",
            };
          }));
        } catch (e) { console.error("[app-audio] pw-dump parse:", e.message); resolve([]); }
      });
    });
  },
  start(id, onChunk) {
    const node = id.split(":")[1];
    const child = spawn("pw-record", [
      "--target", node,
      // If the app's stream is gone (or never matched), fail rather than fall
      // back to the default source: that would share the person's microphone.
      "-P", "{ node.dont-fallback = true, node.dont-reconnect = true }",
      "--rate", String(RATE), "--channels", String(CHANNELS),
      "--format", "f32", "-",
    ]);
    return pcmFromChild(child, onChunk);
  },
};

const platform = process.platform === "win32" ? windows : process.platform === "linux" ? linux : null;

// Desktop-capturer ids look like "window:<id>:0" and "screen:<id>:0". On
// Windows the window id is the HWND.
function parseSourceId(sourceId) {
  const [kind, id] = String(sourceId).split(":");
  return { kind, id };
}

// audioForShare decides what sound goes with a screen share, so the user never
// has to pick an app separately (Etheri's feedback on the first test build):
//   a window        -> the application that owns it (and its child processes)
//   the whole screen -> everything EXCEPT take-back itself, so the call isn't
//                      echoed back to the people in it
// Returns { audioId, label } — audioId null when nothing can be captured, with
// the label saying why.
async function audioForShare(sourceId, selfPid) {
  const { kind, id } = parseSourceId(sourceId);
  if (process.platform === "win32") {
    if (kind === "screen") {
      return { audioId: `except:${selfPid}`, label: "All your computer's sound, except take-back" };
    }
    if (kind === "window") {
      const owner = await windows.resolveWindow(id);
      return owner
        ? { audioId: `hwnd:${id}`, label: `Sound from ${owner.name}` }
        : { audioId: null, label: "Couldn't find the app behind this window, so no sound" };
    }
  }
  if (process.platform === "linux") {
    return linuxAudioForShare(kind, id, selfPid);
  }
  return { audioId: null, label: `Sharing sound isn't supported on ${process.platform} yet` };
}

// Linux: X11 windows carry their process id in _NET_WM_PID, and every app
// playing audio is a PipeWire node tagged with application.process.id. That is
// often a child of the window's process (Chromium and Electron apps play from
// an audio utility process), so a descendant counts if it runs the same
// program: a terminal or launcher's window must not pick up the sound of
// every app started from it. Wayland hides window ownership, so there it
// can't be matched.
async function linuxAudioForShare(kind, id, selfPid) {
  if (kind !== "window") {
    return { audioId: null, label: "Whole-screen sound isn't supported on Linux yet" };
  }
  const pid = await new Promise((resolve) => {
    execFile("xprop", ["-id", id, "_NET_WM_PID"], { timeout: 3000 }, (err, out) => {
      const m = !err && /=\s*(\d+)/.exec(out || "");
      resolve(m ? Number(m[1]) : null);
    });
  });
  if (!pid) return { audioId: null, label: "Couldn't tell which app owns this window, so no sound" };
  // take-back's own sound is the call: sharing it would echo everyone back.
  if (pid === selfPid) return { audioId: null, label: "take-back's own window, so no sound" };
  const apps = (await linux.list()).filter((a) => a.pid && descendsFrom(a.pid, pid));
  // An app can hold several streams, some idle; the one playing is the one meant.
  const app = apps.find((a) => a.running) || apps[0];
  return app
    ? { audioId: app.id, label: `Sound from ${app.name}` }
    : { audioId: null, label: "This app isn't playing any sound right now" };
}

// descendsFrom reports whether pid is root, or a descendant of it reached
// only through processes running the same program as root.
function descendsFrom(pid, root) {
  const exe = (p) => { try { return fs.readlinkSync(`/proc/${p}/exe`); } catch (_) { return null; } };
  const program = exe(root);
  for (let p = pid, hops = 0; p > 1 && hops < 64; hops++) {
    if (p === root) return true;
    if (!program || exe(p) !== program) return false;
    try {
      // Field 4 of /proc/<pid>/stat, after the parenthesised command name.
      const stat = fs.readFileSync(`/proc/${p}/stat`, "utf8");
      p = Number(stat.slice(stat.lastIndexOf(")") + 2).split(" ")[1]);
    } catch (_) { return false; }
  }
  return false;
}

async function list() {
  const apps = platform ? await platform.list() : [];
  // The tone is always offered: it's how you check the pipeline end to end.
  return [...apps, ...tone.list()];
}

function start(id, onChunk) {
  if (id.startsWith("tone:")) return tone.start(id, onChunk);
  if (!platform) throw new Error(`per-app audio isn't implemented on ${process.platform} yet`);
  return platform.start(id, onChunk);
}

module.exports = { list, start, audioForShare, parseSourceId, resolveWindow: windows.resolveWindow, RATE, CHANNELS };
