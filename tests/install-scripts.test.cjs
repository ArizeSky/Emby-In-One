'use strict';
/* Install/update script hardening (S10, static checks).
 *
 * The scripts under test run as root on Linux; this host (Windows dev box) has
 * no bash, so they are verified by scanning their text for the exact
 * structures the fix plan requires, plus a structural lint that is aware of
 * heredoc bodies. Where bash IS available (CI, Linux), each script also gets
 * a real `bash -n` syntax check.
 *
 * What is pinned here:
 *   - verify_download / verify_sha256 fail closed: missing sha256sum, missing
 *     checksum file, and a multi-file checksum without a matching asset-name
 *     entry all abort. The old "fall back to the first 64-hex token on any
 *     line" escape is gone — in a multi-file release that verifies the wrong
 *     file, which is the same as not verifying.
 *   - do_update never auto-executes an unverified installer: the
 *     raw.githubusercontent branch snapshot fallback is removed, and the
 *     release-asset installer passes verify_download before `bash` runs it.
 *   - Docker upgrades keep the operator's Dockerfile/docker-compose.yml; the
 *     new template lands in a separate *.release file for comparison, and is
 *     auto-created only when no file exists yet.
 *   - Release URLs and the compose build arg use the resolved release_tag
 *     (uppercase V), while file names keep the lowercase-v file_version.
 *   - install.sh verifies the Docker repo GPG key fingerprint before trusting
 *     the mirror's key, and installs the compose binary via
 *     temp-file → same-source sha256 → atomic same-directory rename.
 *   - Every temp file under /tmp comes from mktemp. A predictable name can be
 *     pre-created or symlinked by another local user, and the installer asset it
 *     holds is executed by bash as root; cleanup therefore deletes exactly the
 *     paths this run created instead of a $$-prefixed glob.
 *   - A failed service start rolls back and exits non-zero. The old flow checked
 *     is-active once, warned, and then cleared _ROLLBACK_NEEDED anyway, so a dead
 *     service still ended with exit 0 and the backups were discarded as "success".
 *   - Docker source replacement is staged inside PROJECT_DIR (stage → back up →
 *     move into place), so a failed build/start restores the previous tree
 *     instead of leaving deleted sources and no way back.
 */

const test = require('node:test');
const assert = require('node:assert');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');

const root = path.join(__dirname, '..');
const read = name => fs.readFileSync(path.join(root, name), 'utf8');
const cli = read('emby-in-one-cli.sh');
const releaseInstall = read('release-install.sh');
const install = read('install.sh');

const hasBash = (() => {
  try {
    return spawnSync('bash', ['--version'], { encoding: 'utf8' }).status === 0;
  } catch {
    return false;
  }
})();

/* ── Structural lint ─────────────────────────────────────────────────────── */

// Returns the script's code lines: heredoc bodies are data (skipped), comment
// lines and trailing comments are stripped. `<<<` here-strings do not open a
// heredoc body, so they are left alone.
function codeLines(text) {
  const out = [];
  let heredoc = null;
  for (const line of text.split('\n')) {
    if (heredoc !== null) {
      if (line.trim() === heredoc) heredoc = null;
      continue;
    }
    const m = line.match(/<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?\s*$/);
    if (m) {
      heredoc = m[1];
      out.push(line);
      continue;
    }
    out.push(line.replace(/(^|\s)#.*$/, ''));
  }
  return out.filter(l => l.trim() !== '');
}

function assertBlockStructure(name, text) {
  const code = codeLines(text).join('\n');
  const count = re => (code.match(re) || []).length;

  // Word-boundary counts of shell keywords. awk programs embedded in single
  // quotes can contain `if (...)` — but never `then`/`fi` — so the invariant
  // `then == elif + fi` holds for shell blocks only and ignores awk. One-line
  // `if ...; then ...; fi` bodies are counted correctly this way too.
  const then = count(/\bthen\b/g);
  const elif = count(/\belif\b/g);
  const fi = count(/\bfi\b/g);
  assert.equal(then - elif, fi, `${name}: ${then} then - ${elif} elif != ${fi} fi`);

  const doKw = count(/\bdo\b/g);
  const done = count(/\bdone\b/g);
  assert.equal(doKw, done, `${name}: ${doKw} do != ${done} done`);

  const caseKw = count(/\bcase\b/g);
  const esac = count(/\besac\b/g);
  assert.equal(caseKw, esac, `${name}: ${caseKw} case != ${esac} esac`);
}

// Every `<<WORD` opener must meet its terminator line; an unterminated heredoc
// would swallow the rest of the file (and break the counts above).
function assertHeredocsClosed(name, text) {
  let heredoc = null;
  for (const line of text.split('\n')) {
    if (heredoc !== null) {
      if (line.trim() === heredoc) heredoc = null;
      continue;
    }
    const m = line.match(/<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?\s*$/);
    if (m) heredoc = m[1];
  }
  assert.equal(heredoc, null, `${name}: heredoc <<${heredoc} is never terminated`);
}

test('structural lint: emby-in-one-cli.sh blocks balance', () => {
  assertBlockStructure('emby-in-one-cli.sh', cli);
  assertHeredocsClosed('emby-in-one-cli.sh', cli);
});
test('structural lint: release-install.sh blocks balance', () => {
  assertBlockStructure('release-install.sh', releaseInstall);
  assertHeredocsClosed('release-install.sh', releaseInstall);
});
test('structural lint: install.sh blocks balance', () => {
  assertBlockStructure('install.sh', install);
  assertHeredocsClosed('install.sh', install);
});

/* ── bash -n when bash exists ────────────────────────────────────────────── */

for (const name of ['emby-in-one-cli.sh', 'release-install.sh', 'install.sh']) {
  test(`bash -n ${name}`, { skip: !hasBash && 'bash not available on this host' }, () => {
    const r = spawnSync('bash', ['-n', path.join(root, name)], { encoding: 'utf8' });
    assert.equal(r.status, 0, `bash -n failed: ${r.stderr || '(no stderr)'}`);
  });
}

/* ── emby-in-one-cli.sh: verify_download fails closed ───────────────────── */

test('cli verify_download: missing sha256sum aborts instead of skipping', () => {
  assert.match(cli, /系统缺少 sha256sum，无法校验下载内容，已中止安装/);
  assert.doesNotMatch(cli, /已跳过完整性校验/);
});

test('cli verify_download: missing checksum file aborts instead of skipping', () => {
  assert.match(cli, /未找到校验和文件: \$\{url\}\.sha256，无校验不安装，已中止/);
  assert.doesNotMatch(cli, /该 Release 未提供 \$\{asset_name\}\.sha256/);
});

test('cli verify_download: multi-file checksums must match the asset name', () => {
  // The first-line fallback verified the wrong file in a multi-file release.
  assert.doesNotMatch(cli, /expected=\$\(awk '\{print \$1\}'/);
  assert.match(cli, /name == want \{ print \$1; exit \}/);
  assert.match(cli, /未找到 \$\{asset_name\} 的条目，或格式无法识别/);
});

test('cli verify_download: pre-V1.4.4 releases stay installable (compat window)', () => {
  // V1.4.3 and earlier never published .sha256 artifacts; skipping for those
  // exact tags is the documented window, resolved from the download URL.
  assert.match(cli, /version_le "\$release_tag" "V1\.4\.3"/);
  assert.match(cli, /release_tag="\$\{url#\*\/releases\/download\/\}"/);
});

/* ── emby-in-one-cli.sh: installer execution gating ──────────────────────── */

test('cli do_update: no unverified raw.githubusercontent installer fallback', () => {
  assert.doesNotMatch(cli, /raw\.githubusercontent\.com/);
});

test('cli do_update: release installer is verified before it is executed', () => {
  const doUpdate = cli.slice(cli.indexOf('do_update() {'), cli.indexOf('do_update_custom() {'));
  assert.ok(doUpdate.length > 0, 'do_update() body not found');
  const verifyIdx = doUpdate.indexOf('verify_download "${tmp_script}" "${installer_url}"');
  const execIdx = doUpdate.indexOf('bash "${installer}"');
  assert.ok(verifyIdx > -1, 'installer is not passed through verify_download');
  assert.ok(execIdx > -1, 'installer execution not found');
  assert.ok(verifyIdx < execIdx, 'installer must be verified before bash runs it');
  assert.match(doUpdate, /安装脚本完整性校验未通过，已中止更新（不执行未校验脚本）/);
});

/* ── emby-in-one-cli.sh: upgrade keeps operator templates ────────────────── */

test('cli docker upgrade: existing Dockerfile/compose are preserved', () => {
  const fn = cli.slice(
    cli.indexOf('download_and_install_docker() {'),
    cli.indexOf('download_and_install_binary() {'),
  );
  assert.ok(fn.length > 0, 'download_and_install_docker() body not found');

  // New template goes to a side file when the operator already has one…
  assert.match(fn, /Dockerfile\.release/);
  assert.match(fn, /docker-compose\.yml\.release/);
  // …and is auto-created only when nothing exists yet.
  assert.match(fn, /if \[\[ ! -f "\$\{PROJECT_DIR\}\/Dockerfile" \]\]/);
  assert.match(fn, /if \[\[ ! -f "\$\{PROJECT_DIR\}\/docker-compose\.yml" \]\]/);
  // The old unconditional overwrite is gone.
  assert.doesNotMatch(fn, /cp -f "\$\{src_dir\}\/Dockerfile" "\$\{PROJECT_DIR\}\/Dockerfile"/);
  assert.doesNotMatch(fn, /cat > "\$\{PROJECT_DIR\}\/docker-compose\.yml" <<EOF/);
});

test('cli docker upgrade: compose build arg uses the resolved release tag', () => {
  const fn = cli.slice(
    cli.indexOf('download_and_install_docker() {'),
    cli.indexOf('download_and_install_binary() {'),
  );
  assert.match(fn, /VERSION: \$\{release_tag\}/);
  assert.doesNotMatch(fn, /VERSION: \$\{version_tag\}/);
});

test('cli binary update: panel assets use the resolved release tag', () => {
  const fn = cli.slice(
    cli.indexOf('download_and_install_binary() {'),
    cli.indexOf('do_status() {'),
  );
  assert.match(fn, /releases\/download\/\$\{release_tag\}\/\$\{asset\}/);
  assert.doesNotMatch(fn, /releases\/download\/\$\{version_tag\}\//);
});

/* ── release-install.sh ──────────────────────────────────────────────────── */

test('release-install verify_sha256: no first-line checksum fallback', () => {
  assert.doesNotMatch(releaseInstall, /expected=\$\(awk '\{print \$1\}'/);
  assert.match(releaseInstall, /未找到 \$\{asset_name\} 的条目，或格式无法识别/);
});

test('release-install: downloads land in temp files and move atomically', () => {
  assert.match(releaseInstall, /local tmp="\$\{dest\}\.download\.\$\$"/);
  assert.match(releaseInstall, /mv -f "\$\{tmp\}" "\$\{dest\}"/);
});

/* ── install.sh ──────────────────────────────────────────────────────────── */

test('install.sh: docker repo GPG key fingerprint is verified independently', () => {
  const dockerFn = install.slice(
    install.indexOf('_install_docker_aliyun() {'),
    install.indexOf('if ! command -v docker &>/dev/null'),
  );
  assert.ok(dockerFn.length > 0, '_install_docker_aliyun() body not found');
  // Both the apt and the yum/dnf mirror paths check the fingerprint before
  // trusting the key: the repo file's own gpgkey URL is same-origin with the
  // repo and cannot be the only check.
  const fingerprintChecks = dockerFn.match(/9DC858229FC7DD38854AE2D88D81803C0EBFCD88/g) || [];
  assert.ok(fingerprintChecks.length >= 2, 'expected fingerprint checks in both apt and yum paths');
  assert.match(dockerFn, /gpg --show-keys --with-colons/);
  assert.match(dockerFn, /指纹不匹配/);
  // The key is imported only after the fingerprint matched.
  const checkIdx = dockerFn.indexOf('9DC858229FC7DD38854AE2D88D81803C0EBFCD88');
  const dearmorIdx = dockerFn.indexOf('gpg --dearmor');
  assert.ok(checkIdx > -1 && dearmorIdx > -1 && checkIdx < dearmorIdx, 'fingerprint check must precede key import');
});

test('install.sh: compose binary is downloaded to a temp file and verified', () => {
  const composeBlock = install.slice(
    install.indexOf('Docker Compose 未安装'),
    install.indexOf('# ── 4. 创建项目目录'),
  );
  assert.ok(composeBlock.length > 0, 'compose install block not found');

  // Temp file lives next to the destination so the final mv is an atomic
  // same-filesystem rename, never a half-written executable.
  assert.match(composeBlock, /COMPOSE_TMP="\/usr\/local\/bin\/docker-compose\.download\.\$\$"/);
  assert.match(composeBlock, /mv -f "\$\{COMPOSE_TMP\}" \/usr\/local\/bin\/docker-compose/);
  // The old direct download into the final path is gone.
  assert.doesNotMatch(composeBlock, /-o \/usr\/local\/bin\/docker-compose"\s*$/);

  // Same-source checksum: fetched, matched by asset name, compared.
  assert.match(composeBlock, /"\$\{COMPOSE_URL\}\.sha256"/);
  assert.match(composeBlock, /name == want \{ print \$1; exit \}/);
  assert.doesNotMatch(composeBlock, /COMPOSE_EXPECTED=\$\(awk '\{print \$1\}'/);
  assert.match(composeBlock, /"\$\{COMPOSE_EXPECTED,,\}" != "\$\{COMPOSE_ACTUAL,,\}"/);
  // Missing sha256sum is an abort, not a skip.
  assert.match(composeBlock, /系统缺少 sha256sum，无法校验 Docker Compose 二进制，已中止安装/);
});

test('install.sh: existing Dockerfile/compose are preserved on re-install', () => {
  const layout = install.slice(
    install.indexOf('copy_distribution_layout() {'),
    install.indexOf('copy_project_files_from() {'),
  );
  assert.ok(layout.length > 0, 'copy_distribution_layout() body not found');
  assert.match(layout, /write_runtime_dockerfile_to "\$\{PROJECT_DIR\}\/Dockerfile\.release"/);
  assert.match(layout, /write_runtime_compose_to "\$\{PROJECT_DIR\}\/docker-compose\.yml\.release"/);
  assert.match(layout, /if \[\[ -f "\$\{PROJECT_DIR\}\/Dockerfile" \]\]/);
  assert.match(layout, /if \[\[ -f "\$\{PROJECT_DIR\}\/docker-compose\.yml" \]\]/);
  // The writers take an explicit destination now.
  assert.match(install, /write_runtime_dockerfile_to\(\) \{\n  local dest="\$1"/);
  assert.match(install, /write_runtime_compose_to\(\) \{\n  local dest="\$1"/);
});

/* ── temp-file names (S-2) ───────────────────────────────────────────────── */

test('scripts: temp files use mktemp, never a predictable /tmp name', () => {
  // A fixed name under /tmp can be pre-created (or symlinked) by any local user,
  // and the installer asset it holds is executed by bash as root. The name must
  // be unguessable, which also makes the download window unattractive.
  // Comments may quote the old pattern, so only code lines are checked.
  for (const [name, text] of [['emby-in-one-cli.sh', cli], ['release-install.sh', releaseInstall]]) {
    assert.doesNotMatch(codeLines(text).join('\n'), /\/tmp\/[A-Za-z0-9._-]+-\$\$/, name + ' still derives a /tmp path from $$');
  }
  assert.doesNotMatch(
    codeLines(releaseInstall).join('\n'),
    /rm -f \/tmp\/[A-Za-z0-9._-]+-\$\$\*/,
    'cleanup still globs a $$-prefixed temp name',
  );

  assert.match(cli, /tmp_script=\$\(mktemp \/tmp\/emby-in-one-release-install\.XXXXXX\)/);
  assert.match(cli, /tmp_file=\$\(mktemp \/tmp\/emby-in-one-update\.XXXXXX\)/);
  assert.match(releaseInstall, /TMP_FILE=\$\(mktemp \/tmp\/emby-in-one-install\.XXXXXX\)/);
});

test('release-install cleanup: removes only this run\'s temp files', () => {
  const cleanup = releaseInstall.slice(releaseInstall.indexOf('cleanup() {'), releaseInstall.indexOf('trap cleanup EXIT'));
  assert.ok(cleanup.length > 0, 'cleanup() body not found');
  // mktemp already reserves the name, so there is nothing to pattern-match, and
  // download_verified\'s intermediate file is derived from it.
  assert.match(cleanup, /\[\[ -n "\$\{TMP_FILE:-\}" \]\]/);
  assert.match(cleanup, /rm -f "\$\{TMP_FILE\}" "\$\{TMP_FILE\}"\.download\.\*/);
});

/* ── release-install.sh: a failed start must roll back (S-3a) ────────────── */

test('release-install: service start failure rolls back instead of exiting 0', () => {
  const start = releaseInstall.slice(releaseInstall.indexOf('# ── 启动服务 ──'));
  assert.ok(start.length > 0, 'service start block not found');

  // The old behaviour: one is-active check, then a warn, then the success flag
  // was cleared anyway, so the trap cleanup skipped the rollback and the script
  // exited 0 on a dead service.
  assert.doesNotMatch(start, /服务可能没有正常运行/);

  // Readiness is delegated to service_stays_active, which waits for active and then
  // requires it to stay active: Type=simple units can exit right after start returns.
  assert.match(start, /if service_stays_active "\$\{SERVICE_NAME\}"; then/);
  assert.match(start, /error "服务启动失败，已回滚到安装前的状态/);
  // Non-systemd branch verifies the backgrounded PID is still alive.
  assert.match(start, /kill -0 "\$\{_SERVICE_PID\}"/);

  const flagIdx = start.indexOf('_ROLLBACK_NEEDED=false');
  const failIdx = start.indexOf('error "服务启动失败，已回滚到安装前的状态');
  assert.ok(flagIdx > failIdx, 'the rollback flag must be cleared only after a confirmed start');
});

/* ── emby-in-one-cli.sh: staged, restorable source replacement (S-3b) ────── */

test('cli docker upgrade: source replacement is staged and restorable', () => {
  const fn = cli.slice(cli.indexOf('download_and_install_docker() {'), cli.indexOf('download_and_install_binary() {'));
  assert.ok(fn.length > 0, 'download_and_install_docker() body not found');

  // The old flow deleted the operator\'s source before copying the new one, so a
  // failed build left neither the old tree nor a way to retry.
  assert.doesNotMatch(fn, /rm -rf "\$\{PROJECT_DIR:\?\}\/\$\{item\}"/);

  // Phase 1 stages, phase 2 backs up, phase 3 moves into place — all inside
  // PROJECT_DIR, so every mv is a same-filesystem rename.
  assert.match(fn, /stage_dir=\$\(mktemp -d "\$\{PROJECT_DIR\}\/\.eio-src-staging\.XXXXXX"\)/);
  assert.match(fn, /backup_dir=\$\(mktemp -d "\$\{PROJECT_DIR\}\/\.eio-src-backup\.XXXXXX"\)/);
  assert.match(fn, /mv "\$\{PROJECT_DIR\}\/\$\{item\}" "\$\{backup_dir\}\/\$\{item\}"/);
  assert.match(fn, /mv "\$\{stage_dir\}\/\$\{item\}" "\$\{PROJECT_DIR\}\/\$\{item\}"/);
  // The backup and staging trees must never enter the build context.
  assert.match(read('.dockerignore'), /^\.eio-\*/m);

  // Both compose failures attempt restoration; the helper reports its result.
  const buildFail = fn.slice(fn.indexOf('if ! ( cd "\$\{PROJECT_DIR\}" && compose_cmd build --no-cache ); then'));
  assert.ok(buildFail.length > 0, 'build failure branch not found');
  assert.match(buildFail, /restore_docker_sources/);
  assert.match(fn, /已回退到更新前的源码/);
  assert.match(buildFail, /启动容器失败，正在回退源码/);
  // The build runs in a subshell, so the CLI\'s working directory is untouched.
  assert.match(fn, /\( cd "\$\{PROJECT_DIR\}" && compose_cmd build --no-cache \)/);
  // The downloaded source package survives a failed build for diagnosis/retry.
  assert.ok(
    fn.lastIndexOf('rm -rf "\$\{tmp_dir\}"') > fn.indexOf('启动容器失败，正在回退源码'),
    'the new source package must not be deleted on the failure path',
  );
});

/* ── emby-in-one-cli.sh: staged replacement really restores (S-3b) ──────── */

// Extracts one shell function up to its column-0 terminator. These bodies never
// contain a closing brace at column 0, so the first '\n}\n' ends the function.
function shellFunction(text, header) {
  const start = text.indexOf(header);
  assert.ok(start > -1, header + ' not found');
  const end = text.indexOf('\n}\n', start);
  assert.ok(end > start, header + ' has no terminator');
  return text.slice(start, end + 3);
}

// Runs the real download_and_install_docker() against a throwaway project tree
// with curl/verify_download/compose stubbed out. Static assertions cannot tell
// a broken restore loop from a working one; this executes it.
test('cli docker upgrade: a failed build restores the previous source tree', { skip: !hasBash && 'bash not available on this host' }, () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'eio-cli-sim-'));
  const project = path.join(dir, 'project');
  const build = path.join(dir, 'build', 'emby-in-one');
  const fixture = path.join(dir, 'fixture.tar.gz');
  try {
    // The fake release archive: the tree a real update would install.
    for (const sub of ['cmd', 'internal', 'public']) fs.mkdirSync(path.join(build, sub), { recursive: true });
    const files = {
      'cmd/main.go': 'NEW-MAIN',
      'internal/x.go': 'NEW-INTERNAL',
      'public/index.html': 'NEW-INDEX',
      'go.mod': 'NEW-MOD',
      Dockerfile: 'FROM scratch',
      // Deliberately absent: emby-in-one-cli.sh. The success path copies it to
      // /usr/local/bin/emby-in-one, which a test must never touch.
    };
    for (const [rel, body] of Object.entries(files)) fs.writeFileSync(path.join(build, rel), body + '\n');
    const tar = spawnSync('tar', ['-czf', fixture, '-C', path.join(dir, 'build'), 'emby-in-one'], { encoding: 'utf8' });
    assert.equal(tar.status, 0, 'tar failed: ' + (tar.stderr || ''));

    // The operator's current tree, which a failed build must leave intact.
    for (const sub of ['cmd', 'internal', 'public']) fs.mkdirSync(path.join(project, sub), { recursive: true });
    fs.writeFileSync(path.join(project, 'cmd', 'main.go'), 'OLD-MAIN\n');
    fs.writeFileSync(path.join(project, 'internal', 'x.go'), 'OLD-INTERNAL\n');
    fs.writeFileSync(path.join(project, 'public', 'index.html'), 'OLD-INDEX\n');
    fs.writeFileSync(path.join(project, 'go.mod'), 'OLD-MOD\n');

    const fnPath = path.join(dir, 'fn.sh');
    fs.writeFileSync(fnPath, shellFunction(cli, 'download_and_install_docker() {'));
    const harness = path.join(dir, 'run.sh');
    fs.writeFileSync(harness, [
      'set -u',
      'ROOT=' + dir,
      'PROJECT_DIR=' + project,
      'GITHUB_REPO=ArizeSky/Emby-In-One',
      "RED=''; GREEN=''; YELLOW=''; CYAN=''; BLUE=''; MAGENTA=''; BOLD=''; DIM=''; NC=''",
      'verify_download() { return 0; }',
      'chown() { :; }',
      'compose_cmd() { return 1; } # the rebuild fails',
      'curl() { local dest="" prev=""; for a in "$@"; do if [ "$prev" = "-o" ]; then dest="$a"; fi; prev="$a"; done; [ -n "$dest" ] || return 1; cp "' + fixture + '" "$dest"; }',
      'source ' + fnPath,
      'download_and_install_docker 9.9.9',
      'echo "RC=$?"',
    ].join('\n'));

    const run = spawnSync('bash', [harness], { encoding: 'utf8', env: { ...process.env, TMPDIR: dir } });
    const out = (run.stdout || '') + (run.stderr || '');
    assert.match(out, /RC=1/, 'a failed build must return non-zero:\n' + out);
    assert.match(out, /已回退到更新前的源码/);

    // The previous tree is back, byte for byte.
    for (const [rel, body] of Object.entries({ 'cmd/main.go': 'OLD-MAIN', 'internal/x.go': 'OLD-INTERNAL', 'public/index.html': 'OLD-INDEX', 'go.mod': 'OLD-MOD' })) {
      assert.equal(fs.readFileSync(path.join(project, rel), 'utf8'), body + '\n', rel + ' was not restored');
    }
    // No staging/backup debris, and the downloaded package survives for a retry.
    assert.deepEqual(fs.readdirSync(project).filter((n) => n.startsWith('.eio-src-')), []);
    const kept = /新源码包仍保留在 ([^，\s]+)/.exec(out);
    assert.ok(kept && fs.existsSync(kept[1]), 'the downloaded source package must be kept for a retry');
    fs.rmSync(kept[1], { recursive: true, force: true });
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});test('install.sh: the Docker installer is downloaded and checked, not piped into a shell', () => {
  // `curl ... | bash` runs whatever prefix arrived: a truncated download is still a
  // syntactically valid script that can report success after a half-install, and
  // pipefail only observes curl's own exit code.
  assert.doesNotMatch(codeLines(install).join('\n'), /get\.docker\.com\s*\|\s*(ba)?sh/);

  const block = install.slice(install.indexOf('Docker 未安装，正在安装'), install.indexOf('Docker 安装完成'));
  assert.ok(block.length > 0, 'docker install block not found');
  assert.match(block, /_docker_installer=\$\(mktemp\)/);
  assert.match(block, /-o "\$\{_docker_installer\}" https:\/\/get\.docker\.com/);
  assert.match(block, /\[\[ -s "\$\{_docker_installer\}" \]\]/);
  assert.match(block, /head -c 2/);
  assert.match(block, /rm -f "\$\{_docker_installer\}"/);
  assert.ok(
    block.indexOf('bash "${_docker_installer}"') > block.indexOf('[[ -s "${_docker_installer}" ]]'),
    'the installer must be verified before it is executed',
  );
});
// The rollback must only undo what this run actually did. It used to infer that from
// "PROJECT_DIR has this path", which is wrong in the middle of phase 2: the items not
// yet backed up are still the OLD sources, and moving them into the staging directory
// (deleted right after) destroyed them while the script claimed nothing had changed.
test('cli docker upgrade: a failed backup keeps every old source', { skip: !hasBash && 'bash not available on this host' }, () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'eio-cli-backup-'));
  const project = path.join(dir, 'project');
  const build = path.join(dir, 'build', 'emby-in-one');
  const fixture = path.join(dir, 'fixture.tar.gz');
  try {
    const files = {
      'cmd/main.go': 'NEW-MAIN',
      'internal/x.go': 'NEW-INTERNAL',
      'public/index.html': 'NEW-INDEX',
      'third_party/notes.txt': 'NEW-THIRD',
      'go.mod': 'NEW-MOD',
      Dockerfile: 'FROM scratch',
    };
    for (const rel of Object.keys(files)) fs.mkdirSync(path.dirname(path.join(build, rel)), { recursive: true });
    for (const [rel, body] of Object.entries(files)) fs.writeFileSync(path.join(build, rel), body + '\n');
    const tar = spawnSync('tar', ['-czf', fixture, '-C', path.join(dir, 'build'), 'emby-in-one'], { encoding: 'utf8' });
    assert.equal(tar.status, 0, 'tar failed: ' + (tar.stderr || ''));

    const old = {
      'cmd/main.go': 'OLD-MAIN',
      'internal/x.go': 'OLD-INTERNAL',
      'public/index.html': 'OLD-INDEX',
      'third_party/notes.txt': 'OLD-THIRD',
      'go.mod': 'OLD-MOD',
    };
    for (const rel of Object.keys(old)) fs.mkdirSync(path.dirname(path.join(project, rel)), { recursive: true });
    for (const [rel, body] of Object.entries(old)) fs.writeFileSync(path.join(project, rel), body + '\n');

    const fnPath = path.join(dir, 'fn.sh');
    fs.writeFileSync(fnPath, shellFunction(cli, 'download_and_install_docker() {'));
    const harness = path.join(dir, 'run.sh');
    fs.writeFileSync(harness, [
      'set -u',
      'ROOT=' + dir,
      'PROJECT_DIR=' + project,
      'GITHUB_REPO=ArizeSky/Emby-In-One',
      "RED=''; GREEN=''; YELLOW=''; CYAN=''; BLUE=''; MAGENTA=''; BOLD=''; DIM=''; NC=''",
      'verify_download() { return 0; }',
      'chown() { :; }',
      'compose_cmd() { return 0; }',
      'curl() { local dest="" prev=""; for a in "$@"; do if [ "$prev" = "-o" ]; then dest="$a"; fi; prev="$a"; done; [ -n "$dest" ] || return 1; cp "' + fixture + '" "$dest"; }',
      '# Fail while moving the third item into the backup directory, so phase 2 is',
      '# interrupted with two items backed up and three still in place.',
      'mv() { case "$2" in */.eio-src-backup.*/public) echo "simulated backup failure" >&2; return 1;; esac; command mv "$@"; }',
      'source ' + fnPath,
      'download_and_install_docker 9.9.9',
      'echo "RC=$?"',
    ].join('\n'));

    const run = spawnSync('bash', [harness], { encoding: 'utf8', env: { ...process.env, TMPDIR: dir } });
    const out = (run.stdout || '') + (run.stderr || '');
    assert.match(out, /RC=1/, 'a failed backup must return non-zero:\n' + out);
    assert.match(out, /备份现有源码失败/);

    // Every old file is still there, byte for byte.
    for (const [rel, body] of Object.entries(old)) {
      const target = path.join(project, rel);
      assert.ok(fs.existsSync(target), rel + ' was deleted by the rollback');
      assert.equal(fs.readFileSync(target, 'utf8'), body + '\n', rel + ' was not left as it was');
    }
    // A successful rollback leaves no staging or backup directory behind.
    assert.deepEqual(fs.readdirSync(project).filter((n) => n.startsWith('.eio-src-')), []);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
// A service that reports active and then dies 100ms later used to be accepted: the
// poll broke on the first successful is-active and the install closed its rollback
// window with exit 0. service_stays_active now requires the unit to stay active.
test('release-install: a service that dies right after start is not a success', { skip: !hasBash && 'bash not available on this host' }, () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'eio-stability-'));
  try {
    const fnPath = path.join(dir, 'fn.sh');
    fs.writeFileSync(fnPath, shellFunction(releaseInstall, 'service_stays_active() {'));

    // The stub reports active for the first `activeCalls` is-active calls only,
    // which is exactly the crash-after-start shape. sleep is stubbed out so the
    // window is instant.
    const runWith = (activeCalls) => {
      const harness = path.join(dir, 'run.sh');
      fs.writeFileSync(harness, [
        'set -u',
        'calls=0',
        'sleep() { :; }',
        'systemctl() { calls=$((calls + 1)); if [ "$calls" -le ' + activeCalls + ' ]; then return 0; fi; return 3; }',
        'source ' + fnPath,
        'if service_stays_active unit 2 3; then echo "RESULT=active"; else echo "RESULT=failed"; fi',
      ].join('\n'));
      return spawnSync('bash', [harness], { encoding: 'utf8' });
    };

    // active once, gone by the first stability check: the old flow called this a success.
    const crashing = runWith(1);
    assert.match((crashing.stdout || '') + (crashing.stderr || ''), /RESULT=failed/);

    // Stays active for the whole window.
    const healthy = runWith(99);
    assert.match((healthy.stdout || '') + (healthy.stderr || ''), /RESULT=active/);

    // Never becomes active at all.
    const never = runWith(0);
    assert.match((never.stdout || '') + (never.stderr || ''), /RESULT=failed/);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
// Parking the new copy is the step that makes room for the old one. When it fails, the
// old directory must not be moved onto a path that still holds the new one: mv would
// nest it (cmd/cmd) and the backup would look restored while the old sources are
// buried inside the new tree.
for (const failedCommand of ['build', 'up']) {
  test('cli docker upgrade: a rollback that cannot park the new tree keeps the backup (' + failedCommand + ')', { skip: !hasBash && 'bash not available on this host' }, () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'eio-cli-nest-'));
    const project = path.join(dir, 'project');
    const build = path.join(dir, 'build', 'emby-in-one');
    const fixture = path.join(dir, 'fixture.tar.gz');
    try {
      for (const rel of ['cmd/main.go', 'internal/x.go', 'public/index.html', 'third_party/notes.txt', 'go.mod', 'Dockerfile']) {
        fs.mkdirSync(path.dirname(path.join(build, rel)), { recursive: true });
        fs.writeFileSync(path.join(build, rel), 'NEW\n');
      }
      const tar = spawnSync('tar', ['-czf', fixture, '-C', path.join(dir, 'build'), 'emby-in-one'], { encoding: 'utf8' });
      assert.equal(tar.status, 0, 'tar failed: ' + (tar.stderr || ''));

      const old = { 'cmd/main.go': 'OLD-MAIN', 'internal/x.go': 'OLD-INTERNAL', 'public/index.html': 'OLD-INDEX', 'third_party/notes.txt': 'OLD-THIRD', 'go.mod': 'OLD-MOD' };
      for (const rel of Object.keys(old)) fs.mkdirSync(path.dirname(path.join(project, rel)), { recursive: true });
      for (const [rel, body] of Object.entries(old)) fs.writeFileSync(path.join(project, rel), body + '\n');

      const fnPath = path.join(dir, 'fn.sh');
      fs.writeFileSync(fnPath, shellFunction(cli, 'download_and_install_docker() {'));
      const harness = path.join(dir, 'run.sh');
      fs.writeFileSync(harness, [
        'set -u',
        'ROOT=' + dir,
        'PROJECT_DIR=' + project,
        'GITHUB_REPO=ArizeSky/Emby-In-One',
        "RED=''; GREEN=''; YELLOW=''; CYAN=''; BLUE=''; MAGENTA=''; BOLD=''; DIM=''; NC=''",
        'verify_download() { return 0; }',
        'chown() { :; }',
        'compose_cmd() { [[ "$1" != "' + failedCommand + '" ]]; }',
        'curl() { local dest="" prev=""; for a in "$@"; do if [ "$prev" = "-o" ]; then dest="$a"; fi; prev="$a"; done; [ -n "$dest" ] || return 1; cp "' + fixture + '" "$dest"; }',
        '# Build or up fails, and the rollback cannot park the new cmd/: moving it into the',
        '# discard directory is refused, which is the state that used to produce cmd/cmd.',
        'mv() { case "$1:$2" in */project/cmd:*/.eio-src-staging.*/cmd|*/project/cmd:*/.eio-src-discard.*/cmd) echo "simulated park failure" >&2; return 1;; esac; command mv "$@"; }',
        'source ' + fnPath,
        'download_and_install_docker 9.9.9',
        'echo "RC=$?"',
      ].join('\n'));

      const run = spawnSync('bash', [harness], { encoding: 'utf8', env: { ...process.env, TMPDIR: dir } });
      const out = (run.stdout || '') + (run.stderr || '');
      assert.match(out, /RC=1/);

      // The old tree is NOT nested inside the new one.
      assert.ok(!fs.existsSync(path.join(project, 'cmd', 'cmd')), 'the old cmd/ was nested inside the new one');
      // The un-restorable old source is still in the backup directory, not deleted.
      const backups = fs.readdirSync(project).filter((n) => n.startsWith('.eio-src-backup.'));
      assert.equal(backups.length, 1, 'the backup directory holding the old source must be kept');
      assert.equal(
        fs.readFileSync(path.join(project, backups[0], 'cmd', 'main.go'), 'utf8'),
        'OLD-MAIN\n',
        'the old source must still be recoverable from the kept backup',
      );
      assert.match(out, /回退未能完成/, 'the script must report the incomplete rollback:\n' + out);
      assert.doesNotMatch(out, /已回退(?:到|源码)/, 'an incomplete rollback must not claim it restored the sources:\n' + out);
    } finally {
      fs.rmSync(dir, { recursive: true, force: true });
    }
  });
}
// The success path must not go through the rollback bookkeeping: the backup directory
// is full of the old sources by design, so treating "non-empty backup" as a failed
// rollback printed a warning and left a full copy of the previous source tree behind.
test('cli docker upgrade: a successful update leaves no staging debris and no warning', { skip: !hasBash && 'bash not available on this host' }, () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'eio-cli-ok-'));
  const project = path.join(dir, 'project');
  const build = path.join(dir, 'build', 'emby-in-one');
  const fixture = path.join(dir, 'fixture.tar.gz');
  try {
    for (const rel of ['cmd/main.go', 'internal/x.go', 'public/index.html', 'go.mod', 'Dockerfile']) {
      fs.mkdirSync(path.dirname(path.join(build, rel)), { recursive: true });
      fs.writeFileSync(path.join(build, rel), 'NEW\n');
    }
    const tar = spawnSync('tar', ['-czf', fixture, '-C', path.join(dir, 'build'), 'emby-in-one'], { encoding: 'utf8' });
    assert.equal(tar.status, 0, 'tar failed: ' + (tar.stderr || ''));

    for (const rel of ['cmd/main.go', 'internal/x.go', 'public/index.html', 'go.mod']) {
      fs.mkdirSync(path.dirname(path.join(project, rel)), { recursive: true });
      fs.writeFileSync(path.join(project, rel), 'OLD\n');
    }

    const fnPath = path.join(dir, 'fn.sh');
    fs.writeFileSync(fnPath, shellFunction(cli, 'download_and_install_docker() {'));
    const harness = path.join(dir, 'run.sh');
    fs.writeFileSync(harness, [
      'set -u',
      'ROOT=' + dir,
      'PROJECT_DIR=' + project,
      'GITHUB_REPO=ArizeSky/Emby-In-One',
      "RED=''; GREEN=''; YELLOW=''; CYAN=''; BLUE=''; MAGENTA=''; BOLD=''; DIM=''; NC=''",
      'verify_download() { return 0; }',
      'chown() { :; }',
      'compose_cmd() { return 0; }',
      'curl() { local dest="" prev=""; for a in "$@"; do if [ "$prev" = "-o" ]; then dest="$a"; fi; prev="$a"; done; [ -n "$dest" ] || return 1; cp "' + fixture + '" "$dest"; }',
      'source ' + fnPath,
      'download_and_install_docker 9.9.9',
      'echo "RC=$?"',
    ].join('\n'));

    const run = spawnSync('bash', [harness], { encoding: 'utf8', env: { ...process.env, TMPDIR: dir } });
    const out = (run.stdout || '') + (run.stderr || '');
    assert.match(out, /RC=0/, 'a successful update must return zero:\n' + out);
    assert.doesNotMatch(out, /回退未完成|回退未能完成/, 'a successful update must not warn about a rollback:\n' + out);
    assert.equal(fs.readFileSync(path.join(project, 'cmd', 'main.go'), 'utf8'), 'NEW\n');
    assert.deepEqual(
      fs.readdirSync(project).filter((n) => n.startsWith('.eio-src-')),
      [],
      'a successful update must delete its staging, backup and discard directories',
    );
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
