#!/usr/bin/env python3
"""Build immutable curated archives or a kaede sparse site and its identical offline ZIP."""

import argparse
import base64
import hashlib
import io
import json
import os
from pathlib import Path, PurePosixPath
import re
import stat
import subprocess
import sys
import tarfile
import tempfile
import time
import tomllib
from urllib.request import Request, urlopen
import zipfile


# 仓库根目录、默认 curated 仓库名、离线镜像清单文件名以及小写 64 位 SHA-256 正则。
# Repository root, default curated registry name, offline mirror manifest filename, and lowercase 64-hex SHA-256 pattern.
ROOT = Path(__file__).resolve().parents[1]
REGISTRY = "curated"
MIRROR_MANIFEST = ".kaede-mirror.json"
SHA256 = re.compile(r"[0-9a-f]{64}\Z")


# 计算给定字节序列的内容身份，由归档、文件清单和历史快照共用十六进制表示。
# Compute the lowercase hex SHA-256 identity shared by archives, file manifests, and historical snapshots.
def sha256(data):
    return hashlib.sha256(data).hexdigest()


# 用固定摘要验证输入或派生产物，失败时同时报告对象名称和两个摘要，便于定位变化源。
# Verify an input or derived artifact against its pinned digest, reporting both digests on mismatch.
def check_digest(label, actual, expected):
    if actual != expected:
        raise ValueError(f"{label}: SHA-256 {actual}, expected {expected}")


# 仅在内容发生变化时写入同目录临时文件，关闭后再替换正式路径。
# 异常退出时也要清理未发布的文件。
# Atomically write data via a sibling temp file only when contents changed,
# ensuring unpublished temp files are always cleaned up on failure.
def atomic_write(path, data):
    if path.is_file() and path.read_bytes() == data:
        return
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = tempfile.NamedTemporaryFile(dir=path.parent, delete=False)
    temporary_path = Path(temporary.name)
    try:
        with temporary:
            temporary.write(data)
        temporary_path.replace(path)
    finally:
        temporary_path.unlink(missing_ok=True)


# 读取上游原始归档。只在显式允许联网且本地缺失时下载，新旧输入都必须通过固定摘要校验。
# Load an upstream source archive, downloading only when missing and fetch is enabled.
# Both cached and freshly downloaded bytes must pass pinned SHA-256 verification.
def read_upstream(config, downloads, fetch):
    path = downloads / config["filename"]
    if path.is_file():
        data = path.read_bytes()
    elif fetch:
        request = Request(config["url"], headers={"User-Agent": "kaede-registry-builder"})
        with urlopen(request, timeout=60) as response:
            data = response.read()
        check_digest(path.name, sha256(data), config["sha256"])
        atomic_write(path, data)
        return data
    else:
        raise ValueError(f"missing upstream archive {path}; pass --fetch to download it")
    check_digest(path.name, sha256(data), config["sha256"])
    return data


# 在归档内按指定根目录筛选成员，保留必需的许可文件，再按配方复制和迁移子目录。
# 整个过程无需直接解压到工作区。
# Select archive members under the configured root prefix, retain required licenses,
# and apply copy/relocate rules entirely in memory without unpacking to the workspace.
def select_files(data, config):
    prefix = config["root"] + "/"
    license_files = set(config["licenses"])
    copies = config.get("copies", {})
    patterns = {pattern: False for pattern in config["include"]}
    selected = {}
    mode = "r:bz2" if config["filename"].endswith(".tar.bz2") else "r:gz"
    with tarfile.open(fileobj=io.BytesIO(data), mode=mode) as archive:
        for member in archive:
            if not member.name.startswith(prefix) or member.isdir():
                continue
            path = member.name.removeprefix(prefix)
            # 用带根的 POSIX 路径匹配包含规则，避免只匹配到同名子目录的尾部片段。
            # Match include globs against rooted POSIX paths so rules cannot match trailing directory fragments.
            matching = [pattern for pattern in patterns
                        if PurePosixPath("/" + path).match("/" + pattern)]
            if not matching and path not in license_files and path not in copies:
                continue
            if (not member.isfile() or path in selected or "\\" in path
                    or any(part in ("", ".", "..") for part in path.split("/"))):
                raise ValueError(f"invalid source archive member {member.name}")
            with archive.extractfile(member) as source:
                selected[path] = source.read()
            for pattern in matching:
                patterns[pattern] = True
    # 部分项目只在头文件开头声明作品属于公有领域。按配置逐字节保留指定行数的原始公告。
    # Some projects put their public-domain dedication only at the top of a header;
    # preserve the configured leading lines verbatim as the notice file.
    if notice := config.get("notice"):
        name, lines = notice["name"], notice["lines"]
        original = selected[notice["source"]].splitlines(keepends=True)
        if (name not in license_files or name in selected or not 1 <= lines <= len(original)
                or not re.fullmatch(r"[A-Za-z][A-Za-z0-9_.-]*", name)):
            raise ValueError(f"invalid source notice {name}")
        selected[name] = b"".join(original[:lines])
    # 每条包含规则都必须至少命中一个文件，许可和复制源也要齐全，
    # 防止上游目录调整后悄悄少打包文件。
    # Every include pattern must match at least one file, and all licenses/copy sources
    # must exist so upstream layout changes cannot silently drop files.
    missing = (license_files | copies.keys()) - selected.keys()
    missing.update(pattern for pattern, matched in patterns.items() if not matched)
    if missing:
        raise ValueError(f"missing entries in {config['filename']}: {', '.join(sorted(missing))}")
    for source, destination in copies.items():
        if destination in selected:
            raise ValueError(f"duplicate source archive path {destination}")
        selected[destination] = selected[source]
    for prefix, destination in config.get("relocate", {}).items():
        files = [k for k in selected if k.startswith(prefix + "/")]
        if not files or any(k in license_files for k in files):
            raise ValueError(f"invalid source subtree {prefix}")
        for old in files:
            new = destination + old[len(prefix):]
            if new in selected:
                raise ValueError(f"duplicate source archive path {new}")
            selected[new] = selected.pop(old)
    # 最终路径可能来自复制和重定位配置，不能只依赖最初对归档成员名称的检查。
    # Final paths may originate from copy/relocate rules, so validate them again after remapping.
    for path in selected:
        if "\\" in path or ":" in path or any(p in ("", ".", "..") for p in path.split("/")):
            raise ValueError(f"invalid destination in source archive {path}")
    return selected


# 按仓库读取端的编码计算源码树摘要。补齐隐式父目录后按路径的 UTF-8 字节排序，
# 目录和文件用不同标记编码。
# Compute the canonical source-tree digest matching the Go reader: materialize implicit
# parent directories, sort by UTF-8 path bytes, and encode dirs/files with distinct tags.
def tree_digest(files):
    directories = {str(parent) for path in files for parent in PurePosixPath(path).parents}
    directories.discard(".")
    digest = hashlib.sha256()
    for path in sorted(directories | files.keys(), key=str.encode):
        if path in directories:
            entry = f"D\0{path}\0"
        else:
            # 源码 ZIP 中的普通文件均无执行位。
            # 摘要条目中的零与结尾的空字段用于保持执行位和分隔符一致。
            # Regular files in source ZIPs never carry the executable bit; the "0" and
            # trailing empty field preserve the exact canonical digest framing.
            entry = "\0".join(("F", path, sha256(files[path]), "0", ""))
        digest.update(entry.encode("utf-8"))
    return digest.hexdigest()


# 固定成员顺序、文件类型及权限，使用 ZipInfo 的默认时间，
# 避免归档身份受到宿主文件属性和打包时间影响。
# Build a deterministic ZIP with sorted members, fixed Unix file mode, and default ZipInfo
# timestamps so archive identity never depends on host metadata or build time.
def zip_files(files, compression):
    output = io.BytesIO()
    with zipfile.ZipFile(output, mode="w") as archive:
        for path in sorted(files, key=str.encode):
            member = zipfile.ZipInfo(path)
            member.create_system = 3
            member.external_attr = (stat.S_IFREG | 0o644) << 16
            archive.writestr(member, files[path], compress_type=compression)
    return output.getvalue()


# 先对镜像中每个原始文件计算摘要，再把清单和文件一起打入 ZIP。
# 清单自身不参与它所列的摘要计算。
# Hash every mirror file first, then pack the manifest alongside those files in a deflated ZIP.
# The manifest itself is excluded from the hashes it lists.
def mirror_zip(files):
    paths = sorted(files, key=str.encode)
    manifest = {"format": 1, "files": [
        {"path": path, "sha256": sha256(files[path])} for path in paths
    ]}
    data = (json.dumps(manifest, separators=(",", ":")) + "\n").encode("utf-8")
    return zip_files({**files, MIRROR_MANIFEST: data}, zipfile.ZIP_DEFLATED)


# 按配方给出的补丁摘要读取文件，核对补丁原文并检查是否声明应用后的源码树身份。
# 实际打补丁由仓库处理流程执行。
# Read recipe patches by pinned SHA-256, verify patch bytes, and require a declared
# patched-tree-sha256. Patch application itself happens in the Go registry pipeline.
def read_patches(directory, source):
    patches = source.get("patches", [])
    patched_tree = source.get("patched-tree-sha256")
    files = {}
    if not isinstance(patches, list):
        raise ValueError(f"{directory.name}: patches must be a list of SHA-256 values")
    if patches and (not isinstance(patched_tree, str) or not SHA256.fullmatch(patched_tree)):
        raise ValueError(f"{directory.name}: patches require a patched source tree SHA-256")
    for digest in patches:
        if not isinstance(digest, str) or not SHA256.fullmatch(digest):
            raise ValueError(f"{directory.name}: invalid patch SHA-256 {digest!r}")
        name = f"patches/{digest}.patch"
        data = (directory / name).read_bytes()
        check_digest(f"{directory.name}/{name}", sha256(data), digest)
        files[name] = data
    return files


# 只收集配方明确列出的本地头文件和公告，拒绝符号链接、目录外的来源和重复名称。
# Collect only explicitly listed local headers and the approved notice file,
# rejecting symlinks, path escapes, and duplicate entries.
def local_sources(directory, upstream):
    """Only the explicitly listed, tracked kaede headers enter a first-party archive."""
    # 最早的五个不可变归档使用原版公告，不能统一换成后续版本的文字。
    # The first five immutable archives used the original NOTICE text and must not be migrated.
    notice = upstream.get("notice", "NOTICE")
    if notice not in ("NOTICE", "NOTICE.library"):
        raise ValueError(f"invalid local notice {notice!r}")
    files = {"NOTICE": (ROOT / "ports" / notice).read_bytes()}
    for name in upstream["include"]:
        if (not re.fullmatch(r"include/kaede/[a-z_]+\.h(pp)?", name) or name in files):
            raise ValueError(f"invalid local header {name!r}")
        source = directory / name
        if source.is_symlink() or not source.resolve().is_relative_to(directory.resolve()):
            raise ValueError(f"invalid local source path {source}")
        files[name] = source.read_bytes()
    return files


# 将一个配方转换成索引记录及按摘要寻址的对象。先独立核对源码树和 ZIP 摘要，
# 再从配方、来源说明、许可与补丁计算配方树摘要。
# Package a port recipe into an index entry and content-addressed objects, verifying
# source-tree and ZIP digests before hashing the port tree (recipe, provenance, licenses, patches).
def package_port(directory, downloads, fetch):
    recipe = (directory / "port.toml").read_text(encoding="utf-8")
    provenance = (directory / "upstream.toml").read_text(encoding="utf-8")
    port = tomllib.loads(recipe)
    upstream = tomllib.loads(provenance)
    if upstream.get("kind") == "local":
        files = local_sources(directory, upstream)
    else:
        files = select_files(read_upstream(upstream, downloads, fetch), upstream)
    # 源码成员采用无压缩存储，避免压缩器版本影响相同输入的归档摘要。
    # Store source ZIP entries uncompressed so zlib/compressor versions cannot alter archive digests.
    archive = zip_files(files, zipfile.ZIP_STORED)
    archive_hash = sha256(archive)
    source_hash = tree_digest(files)
    check_digest(f"{directory.name} source tree", source_hash, port["source"]["tree-sha256"])
    check_digest(f"{directory.name} source archive", archive_hash, port["source"]["sha256"])

    # 配方文件与源码归档分开寻址，许可原文同时进入配方目录。
    # 仅修改头文件注释也会改变前面校验的两项源码摘要。
    # Address port metadata separately from source archives while including license texts in the
    # port tree. Even comment-only header edits invalidate both source digests checked above.
    port_files = {"port.toml": recipe.encode("utf-8"), "upstream.toml": provenance.encode("utf-8")}
    port_files.update({name: files[name] for name in upstream["licenses"]})
    port_files.update(read_patches(directory, port["source"]))
    port_hash = tree_digest(port_files)
    entry = {key: port["port"][key] for key in ("name", "version", "revision")}
    entry.update({
        "archive-sha256": archive_hash,
        "source-tree-sha256": source_hash,
        "port-tree-sha256": port_hash,
    })
    objects = {f"ports/{port_hash}/{name}": data for name, data in port_files.items()}
    objects[f"archives/{archive_hash}"] = archive
    return entry, objects


# 以包名、版本和修订号共同标识不可变记录，撤回状态的变化不创建新的包身份。
# Identify an immutable version record by (name, version, revision); yanking does not create a new identity.
def version_identity(entry):
    return entry["name"], entry["version"], entry["revision"]


# 核对并合并旧快照所需的对象。同一修订可被多个快照引用，但其配方和源码摘要必须始终一致。
# Verify and merge objects required by historical registry snapshots. A revision may be
# referenced by multiple snapshots, but its recipe and source digests must stay identical.
def add_history(versions, files, downloads, fetch):
    known = {version_identity(entry): entry for entry in versions}
    history = []
    for snapshot in sorted((ROOT / "ports/history").glob("*/index.json")):
        data = snapshot.read_bytes()
        digest = sha256(data)
        check_digest(str(snapshot), digest, snapshot.parent.name)
        index = json.loads(data)
        if index["format"] != 1 or index["name"] != REGISTRY:
            raise ValueError(f"invalid historical registry index {snapshot}")
        records = {
            version_identity(entry): {key: value for key, value in entry.items() if key != "yanked"}
            for entry in index["versions"]
        }
        if len(records) != len(index["versions"]):
            raise ValueError(f"duplicate version records in {snapshot}")

        for recipe in sorted(snapshot.parent.glob("*/port.toml")):
            entry, objects = package_port(recipe.parent, downloads, fetch)
            identity = version_identity(entry)
            if entry != records.get(identity):
                raise ValueError(f"historical recipe {recipe} differs from its version record")
            if known.get(identity, entry) != entry:
                raise ValueError(f"recipe {identity} changed without a new revision")
            known[identity] = entry
            files.update(objects)

        history.append((snapshot, records))
        files[f"registries/{REGISTRY}/snapshots/{digest}.json"] = data

    # 先收集所有快照中附带的配方，再检查各自引用，
    # 允许历史快照共同使用其他快照已提供的相同修订。
    # Gather recipes from every snapshot before validating references so snapshots can
    # share identical revisions supplied by another snapshot.
    for snapshot, records in history:
        for identity, record in records.items():
            if known.get(identity) != record:
                raise ValueError(f"missing or changed historical recipe {identity} for {snapshot}")


# 即使当前包仍能正常解析，也要拒绝漏装旧修订或把它换成另一个仓库的同名源码。
# Check the replay inventory before publication. Resolving only current names
# would not detect a missing revision or a source from the other namespace.
def sparse_history(registry):
    ports = ROOT / "ports"
    inventory = tomllib.loads((ports / "registry-history.toml").read_text(encoding="utf-8"))
    if inventory["format"] != 1 or inventory["shared"].keys() & inventory[registry].keys():
        raise ValueError("invalid sparse registry history inventory")
    required = inventory["shared"] | inventory[registry]
    recipes = sorted((ports / f"{registry}-history").glob("*/*/port.toml"))
    seen = set()
    for recipe in recipes:
        data = tomllib.loads(recipe.read_text(encoding="utf-8"))
        name, version, revision = version_identity(data["port"])
        key = f"{name}@{version}#{revision}"
        if key in seen:
            raise ValueError(f"duplicate historical recipe {key}")
        seen.add(key)
        if key in required:
            source, pin = data["source"], required[key]
            check_digest(f"{registry}/{key} archive", source["sha256"], pin["archive"])
            check_digest(f"{registry}/{key} tree", source["tree-sha256"], pin["tree"])
    missing = sorted(required.keys() - seen)
    if missing:
        raise ValueError(f"missing historical recipes for {registry}: {', '.join(missing)}")
    return recipes


# 用实际的 kaede 制包命令构建稀疏站点。
# 先在私有目录中完成签名、目录校验和 ZIP 离线消费验证，再发布正式输出。
# Build the sparse kaede site using the real `kaede registry pack` command.
# Complete signing, directory verification, and offline ZIP consumption in a private temp dir before publishing.
def build_site(kaede, downloads, fetch, bundle, output_dir=None, sign_key=None):
    """Use the same packer as package authors. Only expose a fully verified site."""
    kaede = str(kaede.resolve())
    names = []
    with tempfile.TemporaryDirectory(prefix="kaede-site-") as tmp:
        work = Path(tmp)
        site = work / "site"
        env = dict(os.environ, KAEDE_CACHE_DIR=str(work / "cache"))
        env.pop("KAEDE_REGISTRY_DIR", None)
        env.pop("KAEDE_MIRROR", None)
        env.pop("KAEDE_REGISTRY_CONFIG", None)
        # 隔离开发者的默认仓库与本机密钥配置，保证发布验证只使用此次指定的来源。
        # Isolate developer default registries and local key configs so verification only trusts this build.
        env["APPDATA"] = env["XDG_CONFIG_HOME"] = str(work / "config")

        # 子命令统一使用隔离的工作目录、缓存和配置。只有成功退出时才读取标准输出作为下一步的输入。
        # Execute kaede subcommands inside the isolated cwd/cache/config and capture stdout only on success.
        def run(*args):
            return subprocess.run([kaede, *args], cwd=work, env=env, check=True, stdout=subprocess.PIPE).stdout

        # 历史配方先入库，当前配方后入库。离线消费验证只直接请求当前包名，历史版本仍随镜像提供。
        # Pack historical recipes before current ones; offline consumption tests current names directly while keeping history in the mirror.
        history = sparse_history("kaede")
        current = sorted((ROOT / "ports").glob("*/port.toml"))
        signer = None
        for recipe in history + current:
            entry, objects = package_port(recipe.parent, downloads, fetch)
            name = entry["name"]
            if name != recipe.parent.name:
                raise ValueError(f"unexpected package name {name} in {recipe}")
            if recipe in current:
                names.append(name)
            archive = work / f"{name}.zip"
            archive.write_bytes(objects["archives/" + entry["archive-sha256"]])
            port = work / "ports" / entry["port-tree-sha256"]
            for path, data in objects.items():
                if path.startswith("ports/"):
                    atomic_write(work / path, data)
            signing = ["--sign-key", str(sign_key.resolve())] if sign_key else []
            result = json.loads(run("registry", "pack", port, "--source", archive, "--registry-name", "kaede",
                                    "--registry-dir", site, "--json", *signing))
            if sign_key:
                # 以本地签名进程返回的指纹固定签名者身份。即使首次离线验证，也必须先核对站点公钥的摘要，
                # 确认与本地签名者一致后才能将其加入信任配置。
                # Pin the signer fingerprint returned by the local packer. Even for initial offline verification,
                # confirm the site's embedded public key hashes to that fingerprint before trusting it.
                key_id = result.get("signing-key", "")
                if not SHA256.fullmatch(key_id) or (signer and signer != key_id):
                    raise ValueError("missing or inconsistent local signing identity")
                if not signer:
                    signer = key_id
                    envelope = json.loads((site / "config.json").read_bytes())
                    config = json.loads(base64.b64decode(envelope["payload"], validate=True))
                    key = config["trusted-keys"][key_id]
                    raw = base64.b64decode(key, validate=True)
                    if len(raw) != 32 or sha256(raw) != signer:
                        raise ValueError("local signer did not match the registry public key")
                    trust = work / "registries.toml"
                    trust.write_text('offline = true\n[registries.kaede]\nrequire-signature = true\n'
                                     f'[registries.kaede.trusted-keys]\n"{key_id}" = "{key}"\n', encoding="utf-8")
                    env["KAEDE_REGISTRY_CONFIG"] = str(trust)
        if not names:
            raise ValueError("no kaede ports found")
        # 使用客户端独立配置的信任信息，分别验证目录镜像与最终 ZIP。
        # Verify both the directory mirror and the final ZIP using the client's independent trust configuration.
        run("registry", "verify", "--registry-dir", site)
        files = {p.relative_to(site).as_posix(): p.read_bytes() for p in site.rglob("*") if p.is_file()}
        packed = mirror_zip(files)
        mirror = work / "offline.zip"
        mirror.write_bytes(packed)
        run("registry", "verify", "--registry-dir", mirror)
        # 使用刚生成的 ZIP 创建全新的消费工程，检查所有当前包都能离线解析，
        # 且锁文件没有引入其他仓库。
        # Create a fresh consumer project against the generated ZIP to verify every current package
        # resolves offline solely from the kaede registry.
        run("init", "consumer")
        run("add", *names, "--project", "consumer", "--offline", "--registry-dir", mirror)
        lock = tomllib.loads((work / "consumer/kaede.lock").read_text(encoding="utf-8"))
        if {reg["name"] for reg in lock["registry"]} != {"kaede"}:
            raise ValueError("bundled dependencies must resolve entirely from kaede")
        if output_dir is not None:
            # 已发布的非空快照必须逐文件一致，不允许用不同内容覆盖原目录。
            # An existing non-empty snapshot directory must match byte-for-byte; refuse to overwrite differing contents.
            if output_dir.exists() and any(output_dir.iterdir()):
                existing = {p.relative_to(output_dir).as_posix(): p.read_bytes()
                            for p in output_dir.rglob("*") if p.is_file()}
                if existing != files:
                    raise ValueError(f"choose a new snapshot directory, {output_dir} contains different objects")
            else:
                output_dir.parent.mkdir(parents=True, exist_ok=True)
                with tempfile.TemporaryDirectory(dir=output_dir.parent) as pending:
                    staged = Path(pending) / "site"
                    for path, data in files.items():
                        atomic_write(staged / path, data)
                    if output_dir.exists():
                        output_dir.rmdir()
                    # Windows 扫描程序可能短暂占用已写好的目录。
                    # 只重试已知的临时占用错误，目标名称一旦被占用就终止。
                    # Windows scanners may briefly lock a freshly written directory; retry only transient
                    # access/sharing errors and abort if the destination path already exists.
                    for attempt in range(9):
                        try:
                            staged.rename(output_dir)
                            break
                        except PermissionError as err:
                            if (getattr(err, "winerror", None) not in (5, 32)
                                    or attempt == 8 or output_dir.exists()):
                                raise
                            time.sleep(min(0.025 * 2**attempt, 0.4))
        atomic_write(bundle, packed)
    print(f"kaede: {len(names)} packages, SHA-256 {sha256(packed)}")


# 从版本文件确定默认输出位置，分别处理旧版 curated 镜像和 kaede 稀疏仓库，
# 检测到发行签名时拒绝覆盖。
# Derive default output paths from VERSION, handle both legacy curated mirrors and sparse kaede
# sites, and refuse to overwrite a signed release directory.
def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--downloads", type=Path, default=ROOT / ".bootstrap/registry-downloads")
    parser.add_argument("--fetch", action="store_true", help="download missing pinned upstream archives")
    version = (ROOT / "internal/version/VERSION").read_text(encoding="ascii").strip()
    dist = ROOT / "dist" / version
    parser.add_argument("--source", choices=("curated", "kaede"), default="curated")
    parser.add_argument("--kaede", type=Path, help="host kaede binary for sparse publication")
    parser.add_argument("--sign-key", type=Path, help="Ed25519 key for kaede sparse publication")
    parser.add_argument("--output-dir", type=Path)
    parser.add_argument("--bundle", type=Path)
    args = parser.parse_args()
    if ((args.bundle.parent if args.bundle else dist) / "SHA256SUMS.sig").exists():
        parser.error("refusing to replace a signed release, use a fresh --bundle destination")
    if args.source == "kaede":
        if not args.kaede:
            parser.error("--source kaede requires --kaede PATH")
        try:
            build_site(args.kaede, args.downloads, args.fetch, args.bundle or dist / "kaede-registry.zip",
                       args.output_dir or dist / "kaede-registry", args.sign_key)
        except (KeyError, OSError, ValueError, tarfile.TarError, subprocess.CalledProcessError) as error:
            parser.exit(status=1, message=f"{error}\n")
        return
    if args.sign_key or args.kaede:
        parser.error("--sign-key and --kaede require --source kaede")
    args.output_dir = args.output_dir or dist / "offline-registry"
    args.bundle = args.bundle or dist / "kaede-offline-registry.zip"

    try:
        versions, files = [], {}
        for recipe in sorted((ROOT / "ports/curated").glob("*/port.toml")):
            entry, objects = package_port(recipe.parent, args.downloads, args.fetch)
            versions.append(entry)
            files.update(objects)
        if not versions:
            raise ValueError("no curated ports found")
        index = {"format": 1, "name": REGISTRY, "versions": versions}
        index_path = f"registries/{REGISTRY}/index.json"
        index_data = (json.dumps(index, indent=2) + "\n").encode("utf-8")
        # 当前索引仅列出现行版本。历史快照按原始字节保存，并随其依赖的内容对象一并交付。
        # The live index lists only current versions; historical snapshots ship verbatim with all referenced objects.
        add_history(versions, files, args.downloads, args.fetch)

        # 先发布索引引用的对象，最后替换当前索引，避免读取方看到尚未写入的对象。
        # Publish content objects before replacing the live index so readers never observe dangling references.
        for path, data in sorted(files.items()):
            atomic_write(args.output_dir / path, data)
        atomic_write(args.output_dir / index_path, index_data)
        files[index_path] = index_data
        atomic_write(args.bundle, mirror_zip(files))
    except (KeyError, OSError, ValueError, tarfile.TarError) as error:
        parser.exit(status=1, message=f"{error}\n")

    print(f"{REGISTRY}: {len(versions)} ports")
    print(f"Directory: {args.output_dir}")
    print(f"Bundle: {args.bundle}")


if __name__ == "__main__":
    main()
