// dsh-subprocess-oka: remote OKA/E2B implementation of ctx.subprocess.
// Commands run inside an OpenKruise Agents sandbox. The sandbox is the isolation
// boundary, so this provider is not confining and exposes no sandboxMode.
// Built on the E2B JS SDK 2.50.0. Execution is one-shot: cwd and envs are passed
// explicitly on every call.
import { PassThrough } from 'node:stream';
import { SubprocessRuntime } from '@deepseek-ai/dsh-subprocess';
import { Sandbox, CommandExitError } from 'e2b';

function shq(s) { return `'${String(s).replace(/'/g, `'\\''`)}'`; }

// Accumulates bytes and serves offset-based readFrom over a tail window.
class Collector {
  constructor(maxBytes) { this.max = maxBytes; this.buf = Buffer.alloc(0); this.total = 0; }
  push(chunk) {
    const b = Buffer.from(chunk, 'utf8');
    this.total += b.length;
    this.buf = Buffer.concat([this.buf, b]);
    if (this.buf.length > this.max) this.buf = this.buf.subarray(this.buf.length - this.max);
  }
  reader() {
    const self = this;
    return {
      readFrom(fromByte) {
        const head = self.total - self.buf.length;
        const lossy = fromByte < head;
        const start = lossy ? 0 : fromByte - head;
        const text = self.buf.subarray(start).toString('utf8');
        return { text, nextOffset: self.total, lossy };
      },
    };
  }
}

class OkaHandle {
  constructor(runtime, spec) {
    this.spec = spec;
    this.runtime = runtime;
    this.stdin = spec.stdio.stdin === 'pipe' ? new PassThrough() : undefined;
    this.stdout = spec.stdio.stdout === 'pipe' ? new PassThrough() : undefined;
    this.stderr = spec.stdio.stderr === 'pipe' ? new PassThrough() : undefined;
    this.control = undefined;
    this.collected = {};
    this._stdoutCol = typeof spec.stdio.stdout === 'object' ? new Collector(spec.stdio.stdout.maxBytes) : null;
    this._stderrCol = typeof spec.stdio.stderr === 'object' ? new Collector(spec.stdio.stderr.maxBytes) : null;
    if (this._stdoutCol) this.collected.stdout = this._stdoutCol.reader();
    if (this._stderrCol) this.collected.stderr = this._stderrCol.reader();
    this._killed = false;
    this._handle = null;
    this.done = this._start();
    this.done.catch(() => {});
    if (spec.signal) {
      if (spec.signal.aborted) this.terminate();
      else spec.signal.addEventListener('abort', () => this.terminate(), { once: true });
    }
  }
  async _start() {
    const sbx = await this.runtime._sandbox();
    if (this.spec.signal?.aborted) throw new Error('aborted before start');
    let cmd = this.spec.argv.map(shq).join(' ');
    // Idle-probe heartbeat (opt-in via config.heartbeatFile): touch the file before
    // and after the command. The wrapper argv carries the heartbeat path so a probe
    // can tell busy from idle, and a long command is never paused mid-flight.
    // The original exit code and output are preserved.
    const hb = this.runtime.config.heartbeatFile;
    if (hb) { const h = shq(hb); cmd = `touch ${h}; ${cmd}; __rc=$?; touch ${h}; exit $__rc`; }
    const envs = {};
    if (this.spec.env) for (const [k, v] of Object.entries(this.spec.env)) if (v !== undefined) envs[k] = v;
    // envd 0.2.10 rejects an explicit stdin argument ("always turned on"); omit it
    // and feed input through sendStdin when needed.
    const h = await sbx.commands.run(cmd, {
      background: true,
      cwd: this.spec.cwd,
      envs,
      timeoutMs: Math.max(this.spec.graceMs + 60000, 120000),
      onStdout: (s) => { this._stdoutCol?.push(s); this.stdout?.write(s); },
      onStderr: (s) => { this._stderrCol?.push(s); this.stderr?.write(s); },
    });
    this._handle = h;
    if (typeof this.spec.stdio.stdin === 'object') { await h.sendStdin(this.spec.stdio.stdin.data); }
    if (this.stdin) this.stdin.on('data', (d) => { h.sendStdin(d.toString()).catch(() => {}); });
    const r = await h.wait();
    this.stdout?.end(); this.stderr?.end();
    return { exitCode: r.exitCode ?? null, signal: null };
  }
  terminate() {
    if (this._killed) return;
    this._killed = true;
    this._handle?.kill().catch(() => {});
  }
  async waitForExit(signal) {
    try { await this.done; } catch { /* outcome is still exposed by done */ }
    return !signal?.aborted;
  }
}

export class OkaSubprocessRuntime extends SubprocessRuntime {
  constructor(ctx, config) {
    super(ctx);
    this.config = config || {};
    this._sbx = null;
    // Release the sandbox when the session ends so a never-timeout sandbox is not
    // left behind. Set config.keepSandbox=true to retain it for reuse.
    ctx.effect(() => {
      return async () => {
        if (this._sbx && !this.config.keepSandbox) {
          try { await this._sbx.kill(); } catch {}
        }
      };
    }, 'oka sandbox teardown');
  }
  async _sandbox() {
    if (this._sbx) return this._sbx;
    if (this._sbxPromise) return this._sbxPromise;   // dedupe concurrent creates
    this._sbxPromise = (async () => {
      const template = this.config.template || 'dsh-sbs';
      const opts = {
        apiKey: process.env.E2B_API_KEY,
        domain: process.env.E2B_DOMAIN,
        requestTimeoutMs: 120000,
      };
      if (this.config.sandboxId) {
        console.error('[oka] connecting sandbox ' + this.config.sandboxId + ' domain=' + process.env.E2B_DOMAIN);
        this._sbx = await Sandbox.connect(this.config.sandboxId, opts);
      } else {
        console.error('[oka] creating sandbox template=' + template + ' domain=' + process.env.E2B_DOMAIN);
        const co = { ...opts, metadata: { 'e2b.agents.kruise.io/never-timeout': 'true', 'dsh': 'tools-in-sandbox' } };
        // Probe-driven auto-pause: attach traffic-wake rules so exec wakes the sandbox.
        // Pausing itself is driven by the pool probe, not by TTL.
        if (this.config.heartbeatFile) co.lifecycle = { onTimeout: 'pause', autoResume: true };
        this._sbx = await Sandbox.create(template, co);
      }
      console.error('[oka] sandbox ready ' + this._sbx.sandboxId);
      return this._sbx;
    })();
    return this._sbxPromise;
  }
  async resolveExecutable(command, env, signal) {
    if (command.includes('/')) {
      if (!command.startsWith('/')) throw new Error(`relative path with separator rejected: ${command}`);
      return command;
    }
    const sbx = await this._sandbox();
    let r;
    try { r = await sbx.commands.run(`command -v ${shq(command)}`, { timeoutMs: 30000 }); }
    catch (e) { if (e instanceof CommandExitError) r = e; else throw e; }
    const p = (r.stdout || '').trim();
    if (r.exitCode !== 0 || !p) throw new Error(`executable not found: ${command}`);
    return p;
  }
  async terminalEnvironment(signal) {
    return { platform: 'posix', defaultShell: '/bin/bash' };
  }
  spawn(spec) {
    if (spec.signal?.aborted) throw new Error('aborted before spawn');
    if (!Array.isArray(spec.argv) || spec.argv.length === 0) throw new Error('argv required');
    if (!spec.cwd) throw new Error('cwd required');
    return new OkaHandle(this, spec);
  }
  async spawnTerminal(spec) {
    throw new Error('spawnTerminal is not implemented by the OKA provider');
  }
}

export default OkaSubprocessRuntime;