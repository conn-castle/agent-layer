"""Pinned Pier environment adapter for task-defined startup requirements."""

from __future__ import annotations

import asyncio
import contextlib
import hashlib
import json
import os
import re
import shlex
import stat
import tempfile
from collections.abc import AsyncIterator
from pathlib import Path

try:
    import fcntl
except ImportError:  # pragma: no cover - Windows fallback
    fcntl = None  # type: ignore[assignment]

from pier.environments.agent_setup import EGRESS_PROXY_SERVICE
from pier.environments.docker.docker import DockerEnvironment


REMOTE_READINESS_SCRIPT = "/tmp/agent-layer-task-readiness.sh"
REMOTE_AGENT_READINESS_SCRIPT = "/tmp/agent-layer-task-agent-readiness.sh"
REMOTE_STARTUP_SCRIPT = "/tmp/agent-layer-task-startup.sh"

# Task-scoped cached builds (al-benchmark-main, al-benchmark-verifier) are
# keyed by canonical task_id so Go task reclamation can remove them cleanly.
# al-benchmark-egress-proxy is intentionally shared across tasks and concurrent
# processes and is never removed by per-task reclamation.
CACHED_MAIN_IMAGE_REPO = "al-benchmark-main"
CACHED_VERIFIER_IMAGE_REPO = "al-benchmark-verifier"
CACHED_PROXY_IMAGE_REPO = "al-benchmark-egress-proxy"
MAX_TAG_SLUG_LENGTH = 90


def _sanitize_tag_slug(name: str) -> str:
    """Return a lowercase Docker-tag-safe slug matching Go's task reclamation."""
    slug = re.sub(r"[^a-z0-9]+", "-", name.lower()).strip("-")
    if len(slug) > MAX_TAG_SLUG_LENGTH:
        slug = slug[:MAX_TAG_SLUG_LENGTH].rstrip("-")
    return slug or "task"


def _cached_task_tag_prefix(repo: str, task_id: str) -> str:
    """Return a collision-free <repo>:<slug>-<id_hash[:12]>- prefix matching Go."""
    slug = _sanitize_tag_slug(task_id)
    id_hash = hashlib.sha256(task_id.encode("utf-8")).hexdigest()[:12]
    return f"{repo}:{slug}-{id_hash}-"


def _cached_image_lock_dir() -> Path:
    uid = os.getuid() if hasattr(os, "getuid") else None
    xdg_runtime = os.environ.get("XDG_RUNTIME_DIR")
    if xdg_runtime:
        base = Path(xdg_runtime)
        try:
            st = os.lstat(base)
            if (
                stat.S_ISDIR(st.st_mode)
                and (uid is None or st.st_uid == uid)
                and os.access(base, os.W_OK | os.X_OK)
            ):
                lock_dir = base / "al-benchmark-locks"
            else:
                lock_dir = None
        except OSError:
            lock_dir = None
    else:
        lock_dir = None
    if lock_dir is None:
        suffix = f"-{uid}" if uid is not None else ""
        lock_dir = Path(tempfile.gettempdir()) / f"al-benchmark-locks{suffix}"
    os.makedirs(lock_dir, mode=0o700, exist_ok=True)
    st = os.lstat(lock_dir)
    if not stat.S_ISDIR(st.st_mode) or (uid is not None and st.st_uid != uid):
        raise RuntimeError(f"Unsafe image build lock directory: {lock_dir}")
    if stat.S_IMODE(st.st_mode) & 0o077:
        os.chmod(lock_dir, 0o700)
    return lock_dir


def _cached_image_lock_path(tag: str) -> Path:
    digest = hashlib.sha256(tag.encode("utf-8")).hexdigest()[:32]
    return _cached_image_lock_dir() / f"{digest}.lock"


def _hash_tree(root: Path, current: Path, digest: hashlib._Hash) -> None:
    for name in sorted(os.listdir(current)):
        path = current / name
        rel = path.relative_to(root).as_posix().encode("utf-8")
        st = os.lstat(path)
        kind = stat.S_IFMT(st.st_mode)
        if kind == stat.S_IFLNK:
            target = os.readlink(path).encode("utf-8")
            digest.update(b"L\0" + rel + b"\0" + target + b"\0")
        elif kind == stat.S_IFDIR:
            perm = f"{stat.S_IMODE(st.st_mode):04o}".encode("ascii")
            digest.update(b"D\0" + rel + b"\0" + perm + b"\0")
            _hash_tree(root, path, digest)
        elif kind == stat.S_IFREG:
            perm = f"{stat.S_IMODE(st.st_mode):04o}".encode("ascii")
            digest.update(
                b"F\0" + rel + b"\0" + perm + b"\0" + f"{st.st_size}\0".encode("ascii")
            )
            with path.open("rb") as handle:
                while chunk := handle.read(65536):
                    digest.update(chunk)
            digest.update(b"\0")
        else:
            raise RuntimeError(
                f"Unsupported special file in Docker build context: {path}"
            )


def _hash_build_context(context_dir: Path, *extra_tokens: str) -> str:
    """Return a deterministic SHA-256 hex digest over a Docker build context."""
    digest = hashlib.sha256()
    for token in extra_tokens:
        encoded = token.encode("utf-8")
        digest.update(f"{len(encoded)}:".encode("ascii") + encoded + b"\0")
    digest.update(b"\0")
    _hash_tree(context_dir, context_dir, digest)
    return digest.hexdigest()


def _as_bool(value: object) -> bool:
    if isinstance(value, bool):
        return value
    return str(value).strip().lower() in {"1", "true", "yes"}


class CertifiedDockerEnvironment(DockerEnvironment):
    """Digest-pinned Docker environment certified before the agent starts."""

    _cached_image_locks: dict[str, asyncio.Lock] = {}

    def __init__(
        self,
        *args: object,
        readiness_script: str,
        pinned_image: str,
        task_id: str | None = None,
        agent_context: str | None = None,
        agent_readiness_script: str | None = None,
        startup_script: str | None = None,
        verifier_source_root: str | None = None,
        verifier_context: str | None = None,
        enforce_egress_lockdown: bool = False,
        isolate_agent_verifier_dir: bool = False,
        **kwargs: object,
    ) -> None:
        """Pin the task image and record its task-owned environment programs."""
        self._task_id = task_id
        self._isolate_agent_verifier_dir = _as_bool(isolate_agent_verifier_dir)
        self._readiness_script = Path(readiness_script)
        if not self._readiness_script.is_file():
            raise RuntimeError("Task readiness program is missing")
        self._startup_script = Path(startup_script) if startup_script else None
        self._agent_readiness_script = (
            Path(agent_readiness_script) if agent_readiness_script else None
        )
        if (
            self._agent_readiness_script is not None
            and not self._agent_readiness_script.is_file()
        ):
            raise RuntimeError("Task agent readiness program is missing")
        if self._startup_script is not None and not self._startup_script.is_file():
            raise RuntimeError("Task startup program is missing")
        if verifier_context is not None and verifier_source_root is None:
            raise RuntimeError(
                "verifier_context requires verifier_source_root"
            )
        task_env_config = kwargs.get("task_env_config")
        if task_env_config is None:
            raise RuntimeError("Task environment configuration is missing")
        if _as_bool(enforce_egress_lockdown):
            from pier.models.task.config import NetworkMode

            task_env_config.allow_internet = False
            task_env_config.network_mode = NetworkMode.NO_NETWORK
        environment_dir = Path(str(kwargs.get("environment_dir", ""))).resolve()
        verifier_source = (
            Path(verifier_source_root).resolve() if verifier_source_root else None
        )
        agent_source = Path(agent_context).resolve() if agent_context else None
        if verifier_source is not None and environment_dir.is_relative_to(
            verifier_source
        ):
            self._is_agent_environment = False
            if verifier_context is not None:
                relative = environment_dir.relative_to(verifier_source)
                kwargs["environment_dir"] = Path(str(verifier_context)) / relative
                task_env_config.docker_image = None
            else:
                # Separate verifier running directly from the digest-pinned prebuilt image.
                task_env_config.docker_image = pinned_image
        elif agent_source is not None:
            self._is_agent_environment = True
            kwargs["environment_dir"] = agent_source
            task_env_config.docker_image = None
        else:
            self._is_agent_environment = True
            task_env_config.docker_image = pinned_image
        self._image_cache_compose_path: Path | None = None
        super().__init__(*args, **kwargs)
        if self._is_agent_environment and self._isolate_agent_verifier_dir:
            verifier_target = str(self._env_paths.verifier_dir)
            self._mounts_json = [
                mount
                for mount in (getattr(self, "_mounts_json", None) or [])
                if mount.get("target") != verifier_target
            ]

    def _validate_definition(self) -> None:
        if not self._is_agent_environment and self.task_env_config.docker_image:
            return
        super()._validate_definition()

    @property
    def _docker_compose_paths(self) -> list[Path]:
        paths = list(super()._docker_compose_paths)
        if self._image_cache_compose_path is not None:
            paths.append(self._image_cache_compose_path)
        return paths

    def _cached_main_image_tag(self, context_dir: Path) -> str:
        repo = (
            CACHED_MAIN_IMAGE_REPO
            if self._is_agent_environment
            else CACHED_VERIFIER_IMAGE_REPO
        )
        prefix = _cached_task_tag_prefix(repo, self._task_id or self.environment_name)
        digest = _hash_build_context(
            context_dir,
            "windows" if self._is_windows_container else "linux",
            "agent" if self._is_agent_environment else "verifier",
        )
        return f"{prefix}{digest[:24]}"

    @classmethod
    @contextlib.asynccontextmanager
    async def _acquire_image_build_lock(cls, tag: str) -> AsyncIterator[None]:
        async with cls._cached_image_locks.setdefault(tag, asyncio.Lock()):
            if fcntl is None:
                yield
                return
            flags = os.O_CREAT | os.O_RDWR | getattr(os, "O_NOFOLLOW", 0)
            fd = os.open(_cached_image_lock_path(tag), flags, 0o600)
            locked = False
            try:
                while True:
                    try:
                        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                        locked = True
                        break
                    except BlockingIOError:
                        await asyncio.sleep(0.2)
                yield
            finally:
                try:
                    if locked:
                        fcntl.flock(fd, fcntl.LOCK_UN)
                finally:
                    os.close(fd)

    @staticmethod
    def _cached_proxy_image_tag(proxy_dir: Path) -> str:
        digest = _hash_build_context(proxy_dir, "egress-proxy")
        return f"{CACHED_PROXY_IMAGE_REPO}:{digest[:24]}"

    @staticmethod
    async def _image_exists(tag: str) -> bool:
        process = await asyncio.create_subprocess_exec(
            "docker",
            "image",
            "inspect",
            tag,
            stdin=asyncio.subprocess.DEVNULL,
            stdout=asyncio.subprocess.DEVNULL,
            stderr=asyncio.subprocess.DEVNULL,
        )
        try:
            await process.wait()
        except BaseException:
            if process.returncode is None:
                process.kill()
                await process.wait()
            raise
        return process.returncode == 0

    async def _ensure_cached_images(
        self, cached_services: dict[str, str], *, force_build: bool
    ) -> None:
        self._image_cache_compose_path = None
        for service, tag in cached_services.items():
            async with self._acquire_image_build_lock(tag):
                if force_build or not await self._image_exists(tag):
                    if self._image_cache_compose_path is None:
                        self._image_cache_compose_path = (
                            self._write_image_cache_compose(
                                cached_services, pull_never=set()
                            )
                        )
                    await self._run_docker_compose_command(
                        self._build_command(force_build=force_build) + [service]
                    )
        self._image_cache_compose_path = self._write_image_cache_compose(
            cached_services, pull_never=set(cached_services)
        )

    def _write_image_cache_compose(
        self, cached_services: dict[str, str], pull_never: set[str]
    ) -> Path:
        services: dict[str, dict[str, str]] = {}
        for service, tag in cached_services.items():
            entry: dict[str, str] = {"image": tag}
            if service in pull_never:
                entry["pull_policy"] = "never"
            services[service] = entry
        path = self.trial_paths.trial_dir / "docker-compose-image-cache.json"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps({"services": services}, indent=2))
        return path

    async def _start_docker_environment(self, force_build: bool) -> None:
        if self._uses_compose:
            await super().start(force_build=force_build)
            return

        self._prepare_agent_build_context()
        self._prepare_egress_proxy_compose()
        self._resources_compose_path = self._write_resources_compose_file()
        if self._mounts_json:
            self._mounts_compose_path = self._write_mounts_compose_file()

        self._use_prebuilt = bool(
            not force_build
            and self.task_env_config.docker_image
            and self.agent_install_spec is None
        )
        self._validate_daemon_mode()

        cached_services: dict[str, str] = {}
        if not self._use_prebuilt:
            context_dir = self._agent_build_context_dir or self.environment_dir
            main_tag = self._cached_main_image_tag(context_dir)
            cached_services["main"] = main_tag
            self._env_vars.main_image_name = main_tag
        if self._egress_proxy_compose_path is not None:
            proxy_dir = self.trial_paths.trial_dir / "egress-proxy"
            cached_services[EGRESS_PROXY_SERVICE] = self._cached_proxy_image_tag(
                proxy_dir
            )

        if cached_services:
            await self._ensure_cached_images(cached_services, force_build=force_build)

        image_to_check = (
            self.task_env_config.docker_image
            if self._use_prebuilt
            else self._env_vars.main_image_name
        )
        if image_to_check:
            await self._validate_image_os(image_to_check)

        try:
            await self._run_docker_compose_command(["down", "--remove-orphans"])
        except RuntimeError:
            pass

        try:
            await self._run_docker_compose_command(
                ["up", "--no-build", "--detach", "--wait"]
            )
        except RuntimeError:
            if not cached_services:
                raise
            missing = [
                service
                for service, tag in cached_services.items()
                if not await self._image_exists(tag)
            ]
            if not missing:
                raise
            # Recover if a concurrent invocation reclaimed a cached tag between
            # cache inspection and container creation.
            await self._ensure_cached_images(cached_services, force_build=False)
            if image_to_check:
                await self._validate_image_os(image_to_check)
            await self._run_docker_compose_command(
                ["up", "--no-build", "--detach", "--wait"]
            )

        if not self._is_windows_container:
            if self._isolate_agent_verifier_dir:
                if self._is_agent_environment:
                    chmod_dirs = [str(self._env_paths.agent_dir)]
                else:
                    chmod_dirs = [str(self._env_paths.verifier_dir)]
            else:
                chmod_dirs = [
                    str(self._env_paths.agent_dir),
                    str(self._env_paths.verifier_dir),
                ]
            await self.exec(f"chmod 777 {' '.join(chmod_dirs)}")

    async def upload_dir(self, source_dir: Path | str, target_dir: str) -> None:
        if (
            not self._is_agent_environment
            and self._isolate_agent_verifier_dir
            and target_dir.rstrip("/") == str(self._env_paths.artifacts_dir).rstrip("/")
        ):
            patch_path = Path(source_dir) / "model.patch"
            if (
                not patch_path.exists()
                or patch_path.is_symlink()
                or not patch_path.is_file()
            ):
                raise RuntimeError(
                    f"Verifier patch transfer requires a regular non-symlink model.patch in {source_dir}"
                )
            digest_path = self.trial_paths.agent_dir / "submission.sha256"
            if digest_path.exists() or digest_path.is_symlink():
                if digest_path.is_symlink() or not digest_path.is_file():
                    raise RuntimeError(
                        f"Verifier submission digest {digest_path} must be a regular non-symlink file"
                    )
                expected_digest = (
                    digest_path.read_text(encoding="utf-8").strip().lower()
                )
                actual_digest = hashlib.sha256(patch_path.read_bytes()).hexdigest()
                if not expected_digest or actual_digest != expected_digest:
                    raise RuntimeError(
                        f"Verifier model.patch SHA-256 {actual_digest} does not match submission.sha256 {expected_digest}"
                    )
            clean_target = target_dir.rstrip("/")
            clear_result = await self.exec(
                f"mkdir -p {shlex.quote(clean_target)} && "
                f"find {shlex.quote(clean_target)} -mindepth 1 -maxdepth 1 -exec rm -rf -- {{}} +",
                user=0,
            )
            if clear_result.return_code != 0:
                detail = "\n".join(
                    part.strip() for part in (clear_result.stdout, clear_result.stderr) if part and part.strip()
                )
                raise RuntimeError(
                    f"Failed to prepare verifier artifacts directory {clean_target} "
                    f"(exit {clear_result.return_code}){': ' + detail if detail else ''}"
                )
            await self.upload_file(patch_path, f"{clean_target}/model.patch")
            return
        await super().upload_dir(source_dir, target_dir)

    async def start(self, force_build: bool) -> None:
        """Start the pinned container and certify it before provider execution."""
        await self._start_docker_environment(force_build=force_build)
        if not self._is_agent_environment and self._use_prebuilt:
            tests_dir = str(self._env_paths.tests_dir)
            mkdir_result = await self.exec(f"mkdir -p {shlex.quote(tests_dir)}", user=0)
            if mkdir_result.return_code != 0:
                detail = "\n".join(
                    part.strip() for part in (mkdir_result.stdout, mkdir_result.stderr) if part and part.strip()
                )
                raise RuntimeError(
                    f"Failed to create verifier tests directory {tests_dir} "
                    f"(exit {mkdir_result.return_code}){': ' + detail if detail else ''}"
                )
            await self.upload_dir(
                source_dir=self.environment_dir,
                target_dir=tests_dir,
            )
        await self.upload_file(self._readiness_script, REMOTE_READINESS_SCRIPT)
        result = await self.exec(
            f"bash {shlex.quote(REMOTE_READINESS_SCRIPT)}",
            user=0,
        )
        output = "\n".join(
            part.strip() for part in (result.stdout, result.stderr) if part and part.strip()
        )
        if result.return_code != 0:
            detail = f": {output}" if output else ""
            raise RuntimeError(
                f"Task environment readiness program exited with code {result.return_code}{detail}"
            )
        if output:
            self.logger.info("Task environment readiness output:\n%s", output)
        if self._is_agent_environment and self._agent_readiness_script is not None:
            await self.upload_file(
                self._agent_readiness_script, REMOTE_AGENT_READINESS_SCRIPT
            )
            result = await self.exec(
                f"bash {shlex.quote(REMOTE_AGENT_READINESS_SCRIPT)}",
                user=0,
            )
            output = "\n".join(
                part.strip()
                for part in (result.stdout, result.stderr)
                if part and part.strip()
            )
            if result.return_code != 0:
                detail = f": {output}" if output else ""
                raise RuntimeError(
                    f"Task agent readiness program exited with code {result.return_code}{detail}"
                )
            if output:
                self.logger.info("Task agent readiness output:\n%s", output)
        if self._startup_script is not None:
            await self.upload_file(self._startup_script, REMOTE_STARTUP_SCRIPT)
            result = await self.exec(
                f"bash {shlex.quote(REMOTE_STARTUP_SCRIPT)}",
                user=0,
            )
            output = "\n".join(
                part.strip()
                for part in (result.stdout, result.stderr)
                if part and part.strip()
            )
            if result.return_code != 0:
                detail = f": {output}" if output else ""
                raise RuntimeError(
                    f"Task startup program exited with code {result.return_code}{detail}"
                )
            if output:
                self.logger.info("Task startup output:\n%s", output)

    async def stop(self, delete: bool) -> None:
        """Tear down trial resources without removing shared cached task images."""
        if delete and not self._keep_containers and not self._uses_compose:
            await self.prepare_logs_for_host()
            try:
                await self._run_docker_compose_command(
                    ["down", "--volumes", "--remove-orphans"]
                )
            except Exception as exc:
                self.logger.warning("Docker compose down failed: %s", exc)
            self._cleanup_resources_compose_file()
            return
        await super().stop(delete=delete)
