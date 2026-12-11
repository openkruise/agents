// dsh-fs-oka: remote OKA/E2B implementation of ctx.fs.
// Shares one sandbox with subprocess-oka (ctx.subprocess._sandbox()) so that files
// and commands live in the same execution world. Not confining: the sandboxPolicy
// argument is ignored because the sandbox itself is the boundary.
import { posix } from 'node:path';
import { pathToFileURL } from 'node:url';
import { FileSystem } from '@deepseek-ai/dsh-fs';
import { CommandExitError } from 'e2b';
import { applyHunks } from '@deepseek-ai/dsh-fs-patch';

function shq(s) { return `'${String(s).replace(/'/g, `'\\''`)}'`; }
function stale(msg) { const e = new Error(msg || 'stale version'); e.code = 'FS_STALE_VERSION'; throw e; }

export class OkaFileSystem extends FileSystem {
  static inject = ['subprocess'];
  constructor(ctx, config) {
    super(ctx);
    this.config = config || {};
  }
  async _sbx() { return this.ctx.subprocess._sandbox(); }
  async _run(cmd, cwd) {
    const sbx = await this._sbx();
    try {
      const r = await sbx.commands.run(cmd, { cwd: cwd || this.config.workspaceRoot || '/tmp', timeoutMs: 30000 });
      return { exitCode: r.exitCode, stdout: r.stdout || '', stderr: r.stderr || '' };
    } catch (e) {
      if (e instanceof CommandExitError) return { exitCode: e.exitCode, stdout: e.stdout || '', stderr: e.stderr || '' };
      throw e;
    }
  }
  _abs(path, cwd) {
    // The default workspace must be a writable directory inside the sandbox, not '/'.
    const base = cwd || this.config.workspaceRoot || '/tmp';
    if (path.startsWith('/')) return posix.normalize(path);
    return posix.normalize(posix.join(base, path));
  }
  async resolve(path, opts) {
    const abs = this._abs(path, opts?.cwd);
    return { targetKey: abs, displayPath: abs };
  }
  processPath(target) { return String(target.targetKey); }
  fileUrl(target) { return pathToFileURL(this.processPath(target)).href; }
  contains(parent, child) {
    const rel = posix.relative(this.processPath(parent), this.processPath(child));
    return rel === '' || (!rel.startsWith('../') && rel !== '..' && !posix.isAbsolute(rel));
  }
  async stat(target, signal) {
    const p = this.processPath(target);
    const r = await this._run(`stat -c '%F|%s|%Y' ${shq(p)} 2>/dev/null`);
    if (r.exitCode !== 0) return undefined;
    const [kind, size, mtime] = (r.stdout || '').trim().split('|');
    const type = kind === 'directory' ? 'directory' : kind === 'regular file' ? 'file' : 'other';
    return { version: `${size}:${mtime}`, type, size: Number(size) };
  }
  async lstat(path, opts, signal) {
    const abs = this._abs(path, opts?.cwd);
    const r = await this._run(`stat -c '%F|%s|%Y' ${shq(abs)} 2>/dev/null`);
    if (r.exitCode !== 0) return undefined;
    const [kind, size, mtime] = (r.stdout || '').trim().split('|');
    return { version: `${size}:${mtime}`, type: kind === 'directory' ? 'directory' : kind === 'regular file' ? 'file' : 'other', size: Number(size) };
  }
  async readText(target, signal) {
    const sbx = await this._sbx();
    return await sbx.files.read(this.processPath(target));
  }
  async streamText(target, signal) {
    const text = await this.readText(target, signal);
    return (async function* () { yield text; })();
  }
  async readBytes(target, signal, maxBytes) {
    const sbx = await this._sbx();
    const b = await sbx.files.read(this.processPath(target), { format: 'bytes' });
    return new Uint8Array(b).slice(0, maxBytes);
  }
  async readByteRange(target, range, signal) {
    const r = await this._run(`dd if=${shq(this.processPath(target))} bs=1 skip=${range.offset} count=${range.length} 2>/dev/null | base64 -w0`);
    return new Uint8Array(Buffer.from((r.stdout || '').trim(), 'base64'));
  }
  async listDir(target, signal) {
    const p = this.processPath(target);
    const r = await this._run(`find ${shq(p)} -mindepth 1 -maxdepth 1 -printf '%y|%f\\n' 2>/dev/null`);
    return (r.stdout || '').trim().split('\n').filter(Boolean).map((line) => {
      const [t, name] = line.split('|');
      return { name, type: t === 'd' ? 'directory' : t === 'f' ? 'file' : 'other' };
    });
  }
  async writeText(target, content, expected, signal, sandboxPolicy) {
    const p = this.processPath(target);
    const sbx = await this._sbx();
    const cur = await this.stat(target);
    const existed = cur !== undefined;
    // Version guard: replaceIfVersion requires a matching current version;
    // createIfAbsent requires the file not to exist.
    if (expected?.kind === 'replaceIfVersion') {
      if (!existed || cur.version !== expected.version) stale('write replaceIfVersion mismatch');
    } else if (expected?.kind === 'createIfAbsent') {
      if (existed) { const e = new Error('already exists'); e.code = 'FS_ALREADY_EXISTS'; throw e; }
    }
    let before = null;
    if (existed) { try { before = await this.readText(target); } catch { before = null; } }
    await sbx.files.write(p, content);
    const info = await this.stat(target);
    const after = content.replace(/\r\n/g, '\n');
    return { operation: existed ? 'update' : 'create', version: info?.version || '0:0', before, after };
  }
  async editText(target, edit, expected, signal, sandboxPolicy) {
    if (expected?.version !== undefined) {
      const cur0 = await this.stat(target);
      if (!cur0 || cur0.version !== expected.version) stale('edit version mismatch');
    }
    const cur = await this.readText(target);
    const search = edit?.oldString ?? '';
    const replace = edit?.newString ?? '';
    if (!cur.includes(search)) { const e = new Error('edit search not found'); e.code = 'FS_EDIT_NOT_FOUND'; throw e; }
    const next = edit?.replaceAll ? cur.split(search).join(replace) : cur.replace(search, replace);
    const out = await this.writeText(target, next);
    return { version: out.version, before: cur.replace(/\r\n/g, '\n'), after: next.replace(/\r\n/g, '\n') };
  }
  async patchText(target, hunks, expected, signal, sandboxPolicy) {
    if (expected?.version !== undefined) {
      const cur0 = await this.stat(target);
      if (!cur0 || cur0.version !== expected.version) stale('patch version mismatch');
    }
    const cur = await this.readText(target);
    const res = applyHunks(cur, hunks);
    if (!res.ok) { const e = new Error('patch hunk mismatch at line ' + (res.failure?.hunkLineNumber ?? '?')); e.code = 'FS_PATCH_MISMATCH'; throw e; }
    const next = res.after;
    const out = await this.writeText(target, next);
    return { version: out.version, before: cur.replace(/\r\n/g, '\n'), after: next.replace(/\r\n/g, '\n') };
  }
  async deleteFile(target, expected, signal, sandboxPolicy) {
    const p = this.processPath(target);
    if (expected?.version !== undefined) {
      const cur0 = await this.stat(target);
      if (!cur0 || cur0.version !== expected.version) stale('delete version mismatch');
    }
    let before = null; try { before = await this.readText(target); } catch {}
    await this._run(`rm -f ${shq(p)}`);
    return { before };
  }
  async moveFile(source, destination, options, signal, sandboxPolicy) {
    const sp = this.processPath(source), dp = this.processPath(destination);
    if (sp === dp) { const e = new Error('same target'); e.code = 'FS_SAME_TARGET'; throw e; }
    let sourceBefore = null; try { sourceBefore = await this.readText(source); } catch {}
    await this._run(`mkdir -p ${shq(posix.dirname(dp))} && mv ${shq(sp)} ${shq(dp)}`);
    const info = await this.stat(destination);
    const after = (sourceBefore || '').replace(/\r\n/g, '\n');
    return { sourceBefore, destination: { operation: 'create', version: info?.version || '0:0', before: null, after }, sourceDeleted: true };
  }
}

export default OkaFileSystem;