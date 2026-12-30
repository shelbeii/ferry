import contextlib
import errno
import json
import os
import posixpath
import secrets
import shutil
import stat
import sys
import tarfile
import time
import zipfile
import zlib


MAX_SYMLINK_TARGET_LEN = 4096
MAX_SYMLINK_EXPANSIONS = 40
MAX_LINK_STEPS = 4096
PROGRESS_PREFIX = "P\t"
RESULT_PREFIX = "R\t"


def valid_entry_name(name):
    if not name or name == "." or name.startswith("/") or name.endswith("/"):
        return False
    if any(ch in name for ch in ("\\", ":", "\x00", "\r", "\n")):
        return False
    for part in name.split("/"):
        if part in ("", ".", ".."):
            return False
    return True


def strip_leading_dot_slash(raw):
    name = raw
    while name.startswith("./"):
        name = name[2:]
    return name


def normalize_entry_name(raw_name, is_dir):
    if not raw_name or raw_name.startswith("/"):
        return None, False
    name = strip_leading_dot_slash(raw_name)
    if is_dir:
        name = name.rstrip("/")
        if name in ("", "."):
            return None, True
    else:
        if name.endswith("/"):
            return None, False
    if not valid_entry_name(name):
        return None, False
    return name, False


def normalize_hardlink_target(raw_target):
    if not raw_target or raw_target.startswith("/") or raw_target.endswith("/"):
        return None
    target = strip_leading_dot_slash(raw_target)
    if not valid_entry_name(target):
        return None
    return target


def valid_symlink_target_lexical(link_name, target):
    if not target or len(target) > MAX_SYMLINK_TARGET_LEN:
        return False
    if target.startswith("/") or "\\" in target or "\x00" in target:
        return False
    cur = link_name.split("/")[:-1]
    for seg in target.split("/"):
        if seg in ("", "."):
            continue
        if seg == "..":
            if not cur:
                return False
            cur.pop()
            continue
        cur.append(seg)
    return True


def validate_symlink_within_map(link_name, symlink_map):
    segs = link_name.split("/")
    cur = []
    expansions = 0
    steps = 0
    while segs:
        steps += 1
        if steps > MAX_LINK_STEPS:
            return "符号链接解析步骤过多"
        seg = segs.pop(0)
        if seg in ("", "."):
            continue
        if seg == "..":
            if not cur:
                return "链接解析越界"
            cur.pop()
            continue
        next_path = "/".join(cur + [seg])
        if next_path in symlink_map:
            expansions += 1
            if expansions > MAX_SYMLINK_EXPANSIONS:
                return "符号链接嵌套过深或存在环路"
            target = symlink_map[next_path]
            if not target or target.startswith("/") or "\\" in target or "\x00" in target:
                return "符号链接目标无效"
            segs = target.split("/") + segs
            continue
        cur.append(seg)
    return None


def validate_symlink_within_root_disk(tmp_root, real_tmp, link_name):
    segs = link_name.split("/")
    cur = []
    expansions = 0
    steps = 0
    while segs:
        steps += 1
        if steps > MAX_LINK_STEPS:
            return "符号链接解析步骤过多"
        seg = segs.pop(0)
        if seg in ("", "."):
            continue
        if seg == "..":
            if not cur:
                return "链接解析越界"
            cur.pop()
            continue
        next_path = "/".join(cur + [seg])
        full_next = posixpath.join(tmp_root, next_path)
        try:
            st = os.lstat(full_next)
        except (FileNotFoundError, NotADirectoryError):
            st = None
        if st is not None and stat.S_ISLNK(st.st_mode):
            expansions += 1
            if expansions > MAX_SYMLINK_EXPANSIONS:
                return "符号链接嵌套过深或存在环路"
            target = os.readlink(full_next)
            if not target or target.startswith("/") or "\\" in target or "\x00" in target:
                return "符号链接目标无效"
            segs = target.split("/") + segs
            continue
        cur.append(seg)
    real_prefix = real_tmp.rstrip("/") + "/"
    resolved = os.path.realpath(posixpath.join(tmp_root, link_name))
    if resolved != real_tmp and not resolved.startswith(real_prefix):
        return "链接解析越界"
    return None


def copy_regular_file_no_overwrite(src_path, dst_path, file_mode):
    in_flags = os.O_RDONLY
    if hasattr(os, "O_NOFOLLOW"):
        in_flags |= os.O_NOFOLLOW
    out_flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
    if hasattr(os, "O_NOFOLLOW"):
        out_flags |= os.O_NOFOLLOW
    in_fd = os.open(src_path, in_flags)
    try:
        out_fd = os.open(dst_path, out_flags, file_mode)
    except BaseException:
        os.close(in_fd)
        raise
    with os.fdopen(in_fd, "rb") as in_f, os.fdopen(out_fd, "wb") as out_f:
        shutil.copyfileobj(in_f, out_f, 256 * 1024)
    os.chmod(dst_path, file_mode)


_last_progress_at = 0.0


def emit_progress(name, done=0, total=0, force=False):
    global _last_progress_at
    now = time.monotonic()
    if not force and now - _last_progress_at < 0.2:
        return
    _last_progress_at = now
    payload = json.dumps({"name": name, "done": done, "total": total}, ensure_ascii=False)
    sys.stdout.write(PROGRESS_PREFIX + payload + "\n")
    sys.stdout.flush()


def publish_file_no_overwrite(tmp_name, dst_name, dir_fd=None):
    try:
        if dir_fd is not None:
            os.link(tmp_name, dst_name, src_dir_fd=dir_fd, dst_dir_fd=dir_fd)
        else:
            os.link(tmp_name, dst_name)
    except FileExistsError:
        return False
    except OSError as exc:
        if exc.errno in (errno.EPERM, errno.EXDEV, errno.EOPNOTSUPP, errno.ENOSYS):
            try:
                os.lstat(dst_name, dir_fd=dir_fd)
                return False
            except FileNotFoundError:
                pass
            if dir_fd is not None:
                os.rename(tmp_name, dst_name, src_dir_fd=dir_fd, dst_dir_fd=dir_fd)
            else:
                os.rename(tmp_name, dst_name)
            return True
        raise
    os.unlink(tmp_name, dir_fd=dir_fd)
    return True


def zip_info_from_stat(st, arcname, is_dir=False):
    date_time = time.localtime(st.st_mtime)[:6]
    if date_time[0] < 1980:
        date_time = (1980, 1, 1, 0, 0, 0)
    if is_dir and not arcname.endswith("/"):
        arcname += "/"
    zi = zipfile.ZipInfo(arcname, date_time)
    zi.external_attr = (st.st_mode & 0xFFFF) << 16
    if is_dir:
        zi.external_attr |= 0x10
        zi.compress_type = zipfile.ZIP_STORED
        zi.file_size = 0
    else:
        zi.compress_type = zipfile.ZIP_DEFLATED
        zi.file_size = st.st_size
    return zi


def open_entry_nofollow(dir_fd, entry_name, rel_name):
    # 先 lstat 跳过设备节点（避免打开设备驱动产生副作用），再原子 O_NOFOLLOW | O_NONBLOCK 打开并 fstat 复核，
    # 彻底消除 lstat 与 open 之间的符号链接劫持与 FIFO 阻塞 TOCTOU 竞态。
    try:
        lst = os.lstat(entry_name, dir_fd=dir_fd)
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
        raise
    if not stat.S_ISDIR(lst.st_mode) and not stat.S_ISREG(lst.st_mode):
        raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
    flags = os.O_RDONLY
    if hasattr(os, "O_NOFOLLOW"):
        flags |= os.O_NOFOLLOW
    if hasattr(os, "O_NONBLOCK"):
        flags |= os.O_NONBLOCK
    if hasattr(os, "O_CLOEXEC"):
        flags |= os.O_CLOEXEC
    try:
        fd = os.open(entry_name, flags, dir_fd=dir_fd)
    except OSError as exc:
        if exc.errno in (errno.ELOOP, getattr(errno, "ENXIO", -1)):
            raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
        raise
    try:
        st = os.fstat(fd)
    except BaseException:
        os.close(fd)
        raise
    if not stat.S_ISDIR(st.st_mode) and not stat.S_ISREG(st.st_mode):
        os.close(fd)
        raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
    return fd, st


def compress_zip(dst, sources):
    dst = posixpath.normpath(dst)
    if not sources or not dst.lower().endswith(".zip"):
        return {"kind": "bad", "message": "请选择要压缩的项目并指定 .zip 文件名"}
    parent = posixpath.dirname(dst) or "."
    dst_name = posixpath.basename(dst)
    added = set()
    clean_names = []
    for src in sources:
        src = posixpath.normpath(src)
        name = posixpath.basename(src)
        if posixpath.dirname(src) != parent or src == dst or name in added:
            return {"kind": "bad", "message": "请选择同一目录中的不同项目，压缩包应保存在同一目录"}
        added.add(name)
        clean_names.append(name)

    parent_flags = os.O_RDONLY
    if hasattr(os, "O_DIRECTORY"):
        parent_flags |= os.O_DIRECTORY
    if hasattr(os, "O_CLOEXEC"):
        parent_flags |= os.O_CLOEXEC
    parent_fd = os.open(parent, parent_flags)
    try:
        try:
            os.lstat(dst_name, dir_fd=parent_fd)
            return {"kind": "exists", "message": f"{dst} 已经存在，请使用其他名字"}
        except FileNotFoundError:
            pass

        total_bytes = 0

        def scan_size(dir_fd, entry_name, rel_name):
            nonlocal total_bytes
            if not valid_entry_name(rel_name):
                raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
            try:
                lst = os.lstat(entry_name, dir_fd=dir_fd)
            except OSError as exc:
                if exc.errno == errno.ELOOP:
                    raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
                raise
            if stat.S_ISREG(lst.st_mode):
                total_bytes += max(lst.st_size, 0)
                return
            if not stat.S_ISDIR(lst.st_mode):
                raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
            dir_flags = os.O_RDONLY
            if hasattr(os, "O_DIRECTORY"):
                dir_flags |= os.O_DIRECTORY
            if hasattr(os, "O_NOFOLLOW"):
                dir_flags |= os.O_NOFOLLOW
            if hasattr(os, "O_CLOEXEC"):
                dir_flags |= os.O_CLOEXEC
            try:
                fd = os.open(entry_name, dir_flags, dir_fd=dir_fd)
            except OSError as exc:
                if exc.errno in (errno.ELOOP, errno.ENOTDIR):
                    raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
                raise
            try:
                st = os.fstat(fd)
                if not stat.S_ISDIR(st.st_mode):
                    raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
                children = os.listdir(fd)
                for child in children:
                    if not valid_entry_name(child) or "/" in child:
                        raise ValueError(f"不支持的文件名：{child}")
                    scan_size(fd, child, rel_name + "/" + child)
            finally:
                os.close(fd)

        for name in clean_names:
            scan_size(parent_fd, name, name)

        tmp_name = ".ferry-archive-" + secrets.token_hex(12)
        tmp_flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
        if hasattr(os, "O_NOFOLLOW"):
            tmp_flags |= os.O_NOFOLLOW
        if hasattr(os, "O_CLOEXEC"):
            tmp_flags |= os.O_CLOEXEC
        out_fd = os.open(tmp_name, tmp_flags, 0o600, dir_fd=parent_fd)
        published = False
        done_bytes = 0
        try:
            with os.fdopen(out_fd, "wb") as out:
                with zipfile.ZipFile(out, "w", compression=zipfile.ZIP_DEFLATED, allowZip64=True) as zf:
                    def add_entry(dir_fd, entry_name, rel_name):
                        nonlocal done_bytes
                        if not valid_entry_name(rel_name):
                            raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
                        fd, st = open_entry_nofollow(dir_fd, entry_name, rel_name)
                        if stat.S_ISDIR(st.st_mode):
                            try:
                                zi = zip_info_from_stat(st, rel_name, is_dir=True)
                                zf.writestr(zi, b"")
                                children = os.listdir(fd)
                                for child in children:
                                    if not valid_entry_name(child) or "/" in child:
                                        raise ValueError(f"不支持的文件名：{child}")
                                    add_entry(fd, child, rel_name + "/" + child)
                            finally:
                                os.close(fd)
                            return
                        emit_progress(rel_name, done_bytes, total_bytes)
                        zi = zip_info_from_stat(st, rel_name, is_dir=False)
                        try:
                            in_f = os.fdopen(fd, "rb")
                        except BaseException:
                            os.close(fd)
                            raise
                        with in_f, zf.open(zi, "w") as zout:
                            while True:
                                chunk = in_f.read(256 * 1024)
                                if not chunk:
                                    break
                                zout.write(chunk)
                                done_bytes += len(chunk)
                                emit_progress(rel_name, done_bytes, total_bytes)

                    for name in clean_names:
                        add_entry(parent_fd, name, name)
            # 落盘前强刷一次进度：若客户端已取消关闭管道，会在此处触发 BrokenPipeError 并中止发布、清理 tmp。
            emit_progress(dst_name, done_bytes, total_bytes, force=True)
            if not publish_file_no_overwrite(tmp_name, dst_name, dir_fd=parent_fd):
                return {"kind": "exists", "message": f"{dst} 已经存在，请使用其他名字"}
            published = True
            return {"ok": True}
        finally:
            if not published:
                with contextlib.suppress(OSError):
                    os.unlink(tmp_name, dir_fd=parent_fd)
    finally:
        os.close(parent_fd)


def extract_archive(src, dst):
    src = posixpath.normpath(src)
    dst = posixpath.normpath(dst)
    lower = src.lower()
    is_zip = lower.endswith(".zip")
    if not is_zip and not lower.endswith(".tar.gz") and not lower.endswith(".tgz"):
        return {"kind": "bad", "message": "仅支持 .zip、.tar.gz、.tgz 压缩包"}
    if os.path.lexists(dst):
        return {"kind": "exists", "message": f"{dst} 已经存在，请使用其他名字"}
    info = os.lstat(src)
    if not stat.S_ISREG(info.st_mode):
        return {"kind": "bad", "message": "请选择普通压缩文件"}

    parent = posixpath.dirname(dst)
    tmp = posixpath.join(parent, ".ferry-extract-" + secrets.token_hex(12))
    os.mkdir(tmp, 0o700)
    published = False
    try:
        dirs = set()
        non_dirs = set()
        reg_files = set()
        pending_hardlinks = []
        hardlink_map = {}
        pending_symlinks = []
        symlink_map = {}

        def ancestor_paths(name):
            parts = name.split("/")
            for idx in range(1, len(parts)):
                yield "/".join(parts[:idx])

        def register_dir(name, raw_name):
            if name in non_dirs:
                raise ValueError(f"压缩包包含冲突的条目路径：{raw_name}")
            for anc in ancestor_paths(name):
                if anc in non_dirs:
                    raise ValueError(f"压缩包包含冲突的条目路径：{raw_name}")
                dirs.add(anc)
            dirs.add(name)

        def register_non_dir(name, raw_name):
            if name in non_dirs or name in dirs:
                raise ValueError(f"压缩包包含重复或冲突的条目：{raw_name}")
            for anc in ancestor_paths(name):
                if anc in non_dirs:
                    raise ValueError(f"压缩包包含冲突的条目路径：{raw_name}")
                dirs.add(anc)
            non_dirs.add(name)

        def ensure_parent_dir(name):
            parent_rel = posixpath.dirname(name)
            if parent_rel:
                os.makedirs(posixpath.join(tmp, parent_rel), exist_ok=True)

        def write_dir(raw_name):
            name, skip = normalize_entry_name(raw_name, True)
            if skip:
                return
            if name is None:
                raise ValueError(f"压缩包包含不支持的路径或文件类型：{raw_name}")
            register_dir(name, raw_name)
            os.makedirs(posixpath.join(tmp, name), exist_ok=True)

        done_bytes = 0
        total_bytes = 0

        def write_regular(raw_name, mode, reader):
            nonlocal done_bytes
            name, _ = normalize_entry_name(raw_name, False)
            if name is None:
                raise ValueError(f"压缩包包含不支持的路径或文件类型：{raw_name}")
            register_non_dir(name, raw_name)
            ensure_parent_dir(name)
            out_path = posixpath.join(tmp, name)
            emit_progress(name, done_bytes, total_bytes)
            file_mode = 0o600 | (mode & 0o100)
            fd = os.open(out_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, file_mode)
            with os.fdopen(fd, "wb") as out_f:
                while True:
                    chunk = reader.read(256 * 1024)
                    if not chunk:
                        break
                    out_f.write(chunk)
                    done_bytes += len(chunk)
                    emit_progress(name, done_bytes, total_bytes)
            os.chmod(out_path, file_mode)
            reg_files.add(name)

        def record_hardlink(raw_name, raw_target):
            name, _ = normalize_entry_name(raw_name, False)
            if name is None:
                raise ValueError(f"压缩包包含不支持的路径或文件类型：{raw_name}")
            target = normalize_hardlink_target(raw_target)
            if target is None:
                raise ValueError(f"压缩包包含指向外部的链接：{raw_name} → {raw_target}")
            if target == name:
                raise ValueError(f"压缩包包含指向自身的硬链接：{raw_name}")
            register_non_dir(name, raw_name)
            ensure_parent_dir(name)
            pending_hardlinks.append((raw_name, name, raw_target, target))
            hardlink_map[name] = target

        def record_symlink(raw_name, target):
            name, _ = normalize_entry_name(raw_name, False)
            if name is None:
                raise ValueError(f"压缩包包含不支持的路径或文件类型：{raw_name}")
            if not valid_symlink_target_lexical(name, target):
                raise ValueError(f"压缩包包含指向外部的链接：{raw_name} → {target}")
            register_non_dir(name, raw_name)
            ensure_parent_dir(name)
            pending_symlinks.append((raw_name, name, target))
            symlink_map[name] = target

        if is_zip:
            with zipfile.ZipFile(src, "r") as zf:
                infos = zf.infolist()
                total_bytes = sum(max(zi.file_size, 0) for zi in infos if not zi.is_dir())
                for zi in infos:
                    raw_mode = zi.external_attr >> 16
                    fmt = stat.S_IFMT(raw_mode)
                    is_link = fmt == stat.S_IFLNK
                    is_dir = (not is_link) and (zi.is_dir() or fmt == stat.S_IFDIR)
                    is_reg = (not is_link) and ((fmt == 0 and not is_dir) or fmt == stat.S_IFREG)
                    if is_link:
                        with zf.open(zi, "r") as reader:
                            raw_bytes = reader.read(MAX_SYMLINK_TARGET_LEN + 1)
                        if len(raw_bytes) > MAX_SYMLINK_TARGET_LEN:
                            raise ValueError(f"压缩包包含过长的符号链接目标：{zi.filename}")
                        try:
                            target = raw_bytes.decode("utf-8")
                        except UnicodeDecodeError:
                            raise ValueError(f"压缩包包含无效的符号链接目标：{zi.filename}")
                        record_symlink(zi.filename, target)
                    elif is_dir:
                        write_dir(zi.filename)
                    elif is_reg:
                        with zf.open(zi, "r") as reader:
                            write_regular(zi.filename, raw_mode, reader)
                    else:
                        raise ValueError(f"压缩包包含不支持的文件类型：{zi.filename}")
        else:
            with tarfile.open(src, "r:gz") as tf:
                for member in tf:
                    if member.isdir():
                        write_dir(member.name)
                    elif member.isreg():
                        reader = tf.extractfile(member)
                        if reader is None:
                            raise ValueError(f"无法读取压缩包条目：{member.name}")
                        with reader:
                            write_regular(member.name, member.mode, reader)
                    elif member.islnk():
                        record_hardlink(member.name, member.linkname)
                    elif member.issym():
                        record_symlink(member.name, member.linkname)
                    else:
                        raise ValueError(f"压缩包包含不支持的文件类型：{member.name}")

        # Pass 2a：先建立硬链接（此时目录中尚未创建任何符号链接），确保目标均为 Pass 1 解出的普通文件。
        for raw_name, name, raw_target, target in pending_hardlinks:
            root_target = target
            hops = 0
            while root_target in hardlink_map:
                hops += 1
                if hops > MAX_SYMLINK_EXPANSIONS:
                    raise ValueError(f"压缩包包含循环硬链接：{raw_name}")
                root_target = hardlink_map[root_target]
            if root_target not in reg_files:
                raise ValueError(f"压缩包包含指向外部或非普通文件的硬链接：{raw_name} → {raw_target}")
            src_path = posixpath.join(tmp, root_target)
            dst_path = posixpath.join(tmp, name)
            try:
                st = os.lstat(src_path)
            except OSError:
                raise ValueError(f"压缩包包含指向外部或非普通文件的硬链接：{raw_name} → {raw_target}")
            if not stat.S_ISREG(st.st_mode):
                raise ValueError(f"压缩包包含指向外部或非普通文件的硬链接：{raw_name} → {raw_target}")
            try:
                if os.link in os.supports_follow_symlinks:
                    os.link(src_path, dst_path, follow_symlinks=False)
                else:
                    os.link(src_path, dst_path)
            except OSError as exc:
                if exc.errno in (errno.EPERM, errno.EXDEV, errno.EOPNOTSUPP, errno.ENOSYS):
                    copy_regular_file_no_overwrite(src_path, dst_path, 0o600 | (st.st_mode & 0o100))
                else:
                    raise

        # Pass 2b：在落盘前先基于内存链接图全量校验链式相对软链与环路，再统一建立符号链接。
        for raw_name, name, target in pending_symlinks:
            reason = validate_symlink_within_map(name, symlink_map)
            if reason is not None:
                raise ValueError(f"压缩包包含指向外部的链接：{raw_name} → {target}（{reason}）")
        for raw_name, name, target in pending_symlinks:
            os.symlink(target, posixpath.join(tmp, name))

        # Pass 2c：基于真实磁盘 lstat/readlink 与 realpath 做纵深复检，彻底封堵逃逸。
        if pending_symlinks:
            real_tmp = os.path.realpath(tmp)
            for raw_name, name, target in pending_symlinks:
                reason = validate_symlink_within_root_disk(tmp, real_tmp, name)
                if reason is not None:
                    raise ValueError(f"压缩包包含指向外部的链接：{raw_name} → {target}（{reason}）")

        # 落盘前强刷一次进度：客户端已取消时立即触发 BrokenPipeError，确保不发布已取消的解压目录。
        emit_progress(posixpath.basename(dst), done_bytes, total_bytes, force=True)
        if os.path.lexists(dst):
            return {"kind": "exists", "message": f"{dst} 已经存在，请使用其他名字"}
        os.rename(tmp, dst)
        published = True
        return {"ok": True}
    finally:
        if not published:
            with contextlib.suppress(OSError):
                shutil.rmtree(tmp)


try:
    argv = list(sys.argv[1:])
    op = argv[0]
    rest = argv[1:]
    if rest and rest[0].startswith("--token="):
        tok = rest[0][len("--token="):]
        PROGRESS_PREFIX = f"P_{tok}\t"
        RESULT_PREFIX = f"R_{tok}\t"
        rest = rest[1:]
    if op == "compress":
        result = compress_zip(rest[0], rest[1:])
    elif op == "extract":
        result = extract_archive(rest[0], rest[1])
    else:
        result = {"kind": "bad", "message": "未知归档操作"}
except BrokenPipeError:
    sys.exit(1)
except ValueError as exc:
    result = {"kind": "bad", "message": str(exc)}
except PermissionError as exc:
    result = {"kind": "permission", "message": exc.strerror or "没有权限"}
except FileNotFoundError as exc:
    result = {"kind": "notfound", "message": exc.strerror or "不存在"}
except FileExistsError:
    result = {"kind": "exists", "message": "目标已经存在"}
except (zipfile.BadZipFile, tarfile.TarError, zlib.error, EOFError, OSError, RuntimeError, NotImplementedError) as exc:
    result = {"kind": "failed", "message": str(exc)}
except Exception as exc:
    result = {"kind": "failed", "message": str(exc) or exc.__class__.__name__}

try:
    sys.stdout.write(RESULT_PREFIX + json.dumps(result, ensure_ascii=False) + "\n")
    sys.stdout.flush()
except BrokenPipeError:
    sys.exit(1)
