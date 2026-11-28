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
import zipfile


def valid_entry_name(name):
    if not name or name == "." or name.startswith("/") or name.endswith("/"):
        return False
    if any(ch in name for ch in ("\\", ":", "\x00")):
        return False
    for part in name.split("/"):
        if part in ("", ".", ".."):
            return False
    return True


def emit_progress(name):
    sys.stdout.write("P\t" + name + "\n")
    sys.stdout.flush()


def publish_file_no_overwrite(tmp_path, dst_path):
    try:
        os.link(tmp_path, dst_path)
    except FileExistsError:
        return False
    except OSError as exc:
        if exc.errno in (errno.EPERM, errno.EXDEV, errno.EOPNOTSUPP, errno.ENOSYS):
            if os.path.lexists(dst_path):
                return False
            os.rename(tmp_path, dst_path)
            return True
        raise
    os.unlink(tmp_path)
    return True


def compress_zip(dst, sources):
    dst = posixpath.normpath(dst)
    if not sources or not dst.lower().endswith(".zip"):
        return {"kind": "bad", "message": "请选择要压缩的项目并指定 .zip 文件名"}
    if os.path.lexists(dst):
        return {"kind": "exists", "message": f"{dst} 已经存在，请使用其他名字"}
    parent = posixpath.dirname(dst)
    added = set()
    clean_sources = []
    for src in sources:
        src = posixpath.normpath(src)
        name = posixpath.basename(src)
        if posixpath.dirname(src) != parent or src == dst or name in added:
            return {"kind": "bad", "message": "请选择同一目录中的不同项目，压缩包应保存在同一目录"}
        added.add(name)
        clean_sources.append((src, name))

    tmp = posixpath.join(parent, ".ferry-archive-" + secrets.token_hex(12))
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    published = False
    try:
        with os.fdopen(fd, "wb") as out:
            with zipfile.ZipFile(out, "w", compression=zipfile.ZIP_DEFLATED, allowZip64=True) as zf:
                def add_entry(src_path, rel_name):
                    info = os.lstat(src_path)
                    if not valid_entry_name(rel_name) or (not stat.S_ISDIR(info.st_mode) and not stat.S_ISREG(info.st_mode)):
                        raise ValueError(f"压缩包不支持此文件类型或名称：{rel_name}")
                    if stat.S_ISDIR(info.st_mode):
                        zi = zipfile.ZipInfo.from_file(src_path, rel_name + "/")
                        zf.writestr(zi, b"")
                        for entry in os.scandir(src_path):
                            child = entry.name
                            if not valid_entry_name(child) or "/" in child:
                                raise ValueError(f"不支持的文件名：{child}")
                            add_entry(posixpath.join(src_path, child), rel_name + "/" + child)
                        return
                    emit_progress(rel_name)
                    zf.write(src_path, arcname=rel_name, compress_type=zipfile.ZIP_DEFLATED)

                for src_path, name in clean_sources:
                    add_entry(src_path, name)
        if not publish_file_no_overwrite(tmp, dst):
            return {"kind": "exists", "message": f"{dst} 已经存在，请使用其他名字"}
        published = True
        return {"ok": True}
    finally:
        if not published:
            with contextlib.suppress(OSError):
                os.unlink(tmp)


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
        def write_entry(raw_name, mode, is_dir, is_reg, reader):
            name = raw_name
            if name.startswith("./"):
                name = name[2:]
            name = name.rstrip("/")
            if is_dir and (name == "." or name == "" or raw_name == "./"):
                return
            if not valid_entry_name(name) or (not is_dir and not is_reg):
                raise ValueError(f"压缩包包含不支持的路径或文件类型：{raw_name}")
            out_path = posixpath.join(tmp, name)
            if is_dir:
                os.makedirs(out_path, exist_ok=True)
                return
            os.makedirs(posixpath.dirname(out_path), exist_ok=True)
            emit_progress(name)
            file_mode = 0o600 | (mode & 0o100)
            fd = os.open(out_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, file_mode)
            with os.fdopen(fd, "wb") as out_f:
                shutil.copyfileobj(reader, out_f, 256 * 1024)
            os.chmod(out_path, file_mode)

        if is_zip:
            with zipfile.ZipFile(src, "r") as zf:
                for zi in zf.infolist():
                    raw_mode = zi.external_attr >> 16
                    fmt = stat.S_IFMT(raw_mode)
                    is_dir = zi.is_dir() or fmt == stat.S_IFDIR
                    is_reg = (fmt == 0 and not is_dir) or fmt == stat.S_IFREG
                    if is_dir or not is_reg:
                        write_entry(zi.filename, raw_mode, is_dir, is_reg, None)
                    else:
                        with zf.open(zi, "r") as reader:
                            write_entry(zi.filename, raw_mode, False, True, reader)
        else:
            with tarfile.open(src, "r:gz") as tf:
                for member in tf:
                    if member.isdir():
                        write_entry(member.name, member.mode, True, False, None)
                    elif member.isreg():
                        reader = tf.extractfile(member)
                        if reader is None:
                            raise ValueError(f"无法读取压缩包条目：{member.name}")
                        with reader:
                            write_entry(member.name, member.mode, False, True, reader)
                    else:
                        raise ValueError(f"压缩包包含不支持的文件类型：{member.name}")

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
    op = sys.argv[1]
    if op == "compress":
        result = compress_zip(sys.argv[2], sys.argv[3:])
    elif op == "extract":
        result = extract_archive(sys.argv[2], sys.argv[3])
    else:
        result = {"kind": "bad", "message": "未知归档操作"}
except ValueError as exc:
    result = {"kind": "bad", "message": str(exc)}
except PermissionError as exc:
    result = {"kind": "permission", "message": exc.strerror or "没有权限"}
except FileNotFoundError as exc:
    result = {"kind": "notfound", "message": exc.strerror or "不存在"}
except FileExistsError:
    result = {"kind": "exists", "message": "目标已经存在"}
except (zipfile.BadZipFile, tarfile.TarError, EOFError, OSError) as exc:
    result = {"kind": "failed", "message": str(exc)}

sys.stdout.write("R\t" + json.dumps(result, ensure_ascii=False) + "\n")
sys.stdout.flush()
