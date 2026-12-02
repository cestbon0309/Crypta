"""Crypta Telegram plugin.

Send the bot a file, photo, video or audio and it saves it into the shared
downloads folder, then asks the Crypta core to encrypt and upload it. Send a
link and the core downloads it itself; a Baidu netdisk share link, a magnet
link or an ed2k link is fetched through the Baidu account set up on the
server. Send the link of a Telegram message and
the file in it is fetched with the Telegram account the sender logged in with
/login, which reaches messages that cannot be forwarded to a bot. The bot only
talks to the core through its HTTP API, which is all any other download plugin
has to do as well.
"""

import asyncio
from collections import OrderedDict
import html as _html
import logging
import os
import re
import shutil
import threading
import time
import uuid
from pathlib import Path
from urllib.parse import quote, unquote, urlparse

import httpx
from telegram import Message, Update
from telegram.error import BadRequest, NetworkError, RetryAfter, TimedOut
from telegram.ext import Application, CommandHandler, ContextTypes, MessageHandler, filters
from telethon import TelegramClient, errors
from telethon.tl.functions.messages import GetDiscussionMessageRequest

CORE_URL = os.environ.get("CRYPTA_CORE_URL", "http://core:8080").rstrip("/")
TOKEN_FILE = os.environ.get("CRYPTA_ADMIN_TOKEN_FILE", "/data/admin-token")
DOWNLOADS = Path(os.environ.get("CRYPTA_DOWNLOADS", "/downloads"))
REMOTE_DIR = os.environ.get("TELEGRAM_REMOTE_DIR", "Telegram")
ALLOWED = {int(x) for x in re.split(r"[,\s]+", os.environ.get("TELEGRAM_ALLOWED_USERS", "")) if x}
URL_RE = re.compile(r"(?:baidu:)?(?:https?|ftp)://\S+|magnet:\?\S+|ed2k://\S+", re.I)
# A Baidu netdisk share link, and the code that opens it when the text around
# the link gives it ("提取码: abcd") instead of the link itself (?pwd=abcd).
BAIDU_SHARE_RE = re.compile(r"^https?://pan\.baidu\.com/(?:s/|share/init\?surl=)", re.I)
BAIDU_CODE_RE = re.compile(r"提取码\s*[:：]?\s*([0-9A-Za-z]{4})(?![0-9A-Za-z])")
TOKEN = os.environ.get("TELEGRAM_BOT_TOKEN", "")
# The data folder of a self-hosted Bot API server, shared with this container.
API_DIR = Path(os.environ.get("TELEGRAM_API_DIR", "/var/lib/telegram-bot-api"))
# Where the core sees that folder, relative to its downloads folder. When set,
# a fetched file is moved inside the folder instead of copied to the downloads.
API_SHARE = os.environ.get("TELEGRAM_API_SHARE", "").strip("/")


def detect_local_mode(
    local_env: str | None = None,
    api_base: str | None = None,
    api_dir: Path | None = None,
) -> bool:
    """Resolve whether local Bot API file paths should be used.

    Explicit TELEGRAM_LOCAL_MODE=1/0 always wins. When unset, auto-enable local
    mode if TELEGRAM_API_BASE points at a self-hosted Bot API server whose
    shared data folder is mounted into this container, preventing silent
    file duplication and disk exhaustion in /var/lib/telegram-bot-api.
    """
    raw = (os.environ.get("TELEGRAM_LOCAL_MODE", "") if local_env is None else local_env).strip().lower()
    if raw in ("1", "true", "yes"):
        return True
    if raw in ("0", "false", "no"):
        return False
    base = (os.environ.get("TELEGRAM_API_BASE", "") if api_base is None else api_base).strip()
    target_dir = API_DIR if api_dir is None else api_dir
    return bool(base) and target_dir.is_dir()


LOCAL_MODE = detect_local_mode()
# Where each fetched file was moved to: the Bot API server hands the same
# path to every message that carries the same file.
moved: dict[Path, Path] = {}
# A Telegram account reads the messages a bot cannot: api id and hash from
# my.telegram.org, and a folder that keeps each user's login.
ACCOUNT_API_ID = int(os.environ.get("TELEGRAM_API_ID") or 0)
ACCOUNT_API_HASH = os.environ.get("TELEGRAM_API_HASH", "")
SESSIONS = Path(os.environ.get("TELEGRAM_SESSION_DIR", "/sessions"))
# https://t.me/name/12, https://t.me/c/1234567890/12, with a topic id in between or /s/ in front;
# ?comment=34 is a comment under post 12.
LINK_RE = re.compile(r"^https?://(?:t|telegram)\.me/(?:s/)?(?:c/(\d+)|([A-Za-z]\w{3,31}))/(?:\d+/)?(\d+)(?:\?(\S*))?$")
accounts: dict[int, TelegramClient] = {}  # by the bot user who logged in
logins: dict[int, dict] = {}  # logins under way: step, phone, hash
INTERVAL = 1  # seconds between updates of a progress message
BAR = 20        # cells of the main progress bar
BAR_SMALL = 16  # cells of each file's bar in a batch message
# Max simultaneous Bot API getFile downloads. Default 1 gives each file its
# own accurate progress bar and speed while core uploads to Drive in parallel.
DOWNLOAD_CONCURRENT = max(int(os.environ.get("TELEGRAM_DOWNLOAD_CONCURRENT", "1") or 1), 1)
# Max simultaneous Telethon account downloads for t.me message links.
LINK_CONCURRENT = max(int(os.environ.get("TELEGRAM_LINK_CONCURRENT", "3") or 3), 1)
# Automatic retries for transient Telegram download errors (e.g. DC glitches / temporarily unavailable).
DOWNLOAD_RETRIES = max(int(os.environ.get("TELEGRAM_DOWNLOAD_RETRIES", "3") or 0), 0)
DOWNLOAD_RETRY_DELAY = max(float(os.environ.get("TELEGRAM_DOWNLOAD_RETRY_DELAY", "5") or 1), 0.0)
DOWNLOAD_RETRY_MAX_DELAY = 60.0
SEND_GAP = 0.25  # min seconds between outbound messages/edits in one chat
EDIT_GAP = 0.5   # min seconds between non-final progress edits in one chat
# Telegram allows about 20 messages a minute in a group (edits count too),
# against about one a second in a private chat.
GROUP_EDIT_GAP = 3.0  # min seconds between non-final progress edits in a group
REPOST_GAP = 3.0  # min seconds between moving the progress message back to the bottom
# Once every file of a message is saved to Drive, delete that message. In a
# group the bot has to be an admin allowed to delete messages.
DELETE_SOURCE = os.environ.get("TELEGRAM_DELETE_SOURCE", "1").strip().lower() not in ("0", "false", "no", "off")
BOARD_COALESCE = 0.25  # brief delay before first batch message to collect burst arrivals
MAX_BOARD_CHARS = 3800  # stay safely below Telegram's 4096-char message limit

# job id -> (Telegram's id, size) of the files the Bot API server is fetching for us right now
waiting: dict[str, tuple[str, int]] = {}
leftover = 0  # bytes that lay in its temp folder before the first of them
pace = {"at": 0.0, "bytes": 0, "speed": 0}  # how fast that folder grows

_download_sem: asyncio.Semaphore | None = None
_link_sem: asyncio.Semaphore | None = None


def download_sem() -> asyncio.Semaphore:
    global _download_sem
    if _download_sem is None:
        _download_sem = asyncio.Semaphore(DOWNLOAD_CONCURRENT)
    return _download_sem


def link_sem() -> asyncio.Semaphore:
    global _link_sem
    if _link_sem is None:
        _link_sem = asyncio.Semaphore(LINK_CONCURRENT)
    return _link_sem


class ChatPacer:
    """Serializes and throttles outbound Bot API calls per chat."""

    def __init__(self) -> None:
        self.lock = asyncio.Lock()
        self.next_at = 0.0
        self.next_edit_at = 0.0
        self.flood_until = 0.0


_chat_pacers: dict[int, ChatPacer] = {}


def edit_gap(chat_id: int) -> float:
    """Min seconds between progress edits: groups and channels have negative ids."""
    return max(GROUP_EDIT_GAP, EDIT_GAP) if chat_id < 0 else EDIT_GAP


def chat_pacer(chat_id: int) -> ChatPacer:
    p = _chat_pacers.get(chat_id)
    if p is None:
        p = _chat_pacers[chat_id] = ChatPacer()
    return p

log = logging.getLogger("crypta-telegram")


async def delete_message(m: Message) -> bool:
    """Delete a message, paced with the chat's other calls; False if it could not be deleted."""
    pacer = chat_pacer(m.chat_id)
    for attempt in range(3):
        async with pacer.lock:
            wait = max(pacer.flood_until, pacer.next_at) - time.monotonic()
            if wait > 0:
                await asyncio.sleep(wait)
            try:
                await m.delete()
                pacer.next_at = time.monotonic() + SEND_GAP
                return True
            except RetryAfter as e:
                delay = e.retry_after.total_seconds() if hasattr(e.retry_after, "total_seconds") else float(e.retry_after)
                pacer.flood_until = max(pacer.flood_until, time.monotonic() + delay + 0.5)
            except TimedOut:
                pacer.flood_until = max(pacer.flood_until, time.monotonic() + 2.0 * (attempt + 1))
            except Exception as e:
                log.warning("could not delete message %s: %s", getattr(m, "message_id", "?"), e)
                return False
    log.warning("could not delete message %s: Timed out after retries", getattr(m, "message_id", "?"))
    return False

_REDACT_LOCK = threading.Lock()
_SENSITIVE: OrderedDict[str, str] = OrderedDict()
_SENSITIVE_LIMIT = 2048

_RE_UUID = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", re.IGNORECASE)
_RE_BOT_TOKEN = re.compile(r"\bbot\d+:[A-Za-z0-9_-]{20,}\b")
_RE_RAW_TOKEN = re.compile(r"\b\d{6,}:[A-Za-z0-9_-]{20,}\b")
_RE_URL = re.compile(r"https?://[^\s\"'<>]+")
_RE_LINK = re.compile(r"(?:magnet:\?|ed2k://|ftp://)[^\s\"'<>]+", re.I)
_RE_PIKPAK = re.compile(r"pikpak:[^\s\"'<>]+")
_RE_BOT_API_PATH = re.compile(r"/var/lib/telegram-bot-api/[^\s\"':,)\]]+")
_RE_DOWNLOAD_PATH = re.compile(
    r"/downloads/(?!telegram/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/file\b)[^\s\"':,)\]]+",
    re.IGNORECASE,
)
_RE_WIN_PATH = re.compile(r"[A-Za-z]:\\[^\s\"':,)\]]+")


def _add_sensitive(token: str, replacement: str) -> None:
    token = token.strip()
    if not token or token in (".", "/", "\\") or token == replacement or _RE_UUID.match(token):
        return
    with _REDACT_LOCK:
        _SENSITIVE[token] = replacement
        _SENSITIVE.move_to_end(token)
        while len(_SENSITIVE) > _SENSITIVE_LIMIT:
            _SENSITIVE.popitem(last=False)


def register_sensitive(value: str | Path | None, replacement: str) -> None:
    """Remember a filename, path, or URL so log output replaces it with a UUID."""
    if value is None:
        return
    raw = str(value).strip()
    if not raw:
        return
    _add_sensitive(raw, replacement)
    slashed = raw.replace("\\", "/")
    _add_sensitive(slashed, replacement)
    if raw.startswith(("http://", "https://")):
        parsed = urlparse(raw)
        if parsed.path:
            _add_sensitive(parsed.path, replacement)
            pbase = parsed.path.rstrip("/").rsplit("/", 1)[-1]
            if pbase:
                _add_sensitive(pbase, replacement)
            punesc = unquote(parsed.path)
            if punesc != parsed.path:
                _add_sensitive(punesc, replacement)
                pubase = punesc.rstrip("/").rsplit("/", 1)[-1]
                if pubase:
                    _add_sensitive(pubase, replacement)
    base = slashed.rstrip("/").rsplit("/", 1)[-1]
    if base:
        _add_sensitive(base, replacement)
    unesc = unquote(raw)
    if unesc != raw:
        _add_sensitive(unesc, replacement)
        unesc_base = unesc.replace("\\", "/").rstrip("/").rsplit("/", 1)[-1]
        if unesc_base:
            _add_sensitive(unesc_base, replacement)
    esc = quote(raw, safe="/:@")
    if esc != raw:
        _add_sensitive(esc, replacement)


def with_share_code(url: str, text: str) -> str:
    """A Baidu share link with the code the message gives for it, if it has none."""
    if not BAIDU_SHARE_RE.match(url) or "pwd=" in url:
        return url
    # The code that follows the link belongs to it; else the only one there is.
    code = BAIDU_CODE_RE.search(text, text.find(url) + len(url)) or BAIDU_CODE_RE.search(text)
    if not code:
        return url
    return f"{url}{'&' if '?' in url else '?'}pwd={code.group(1)}"


def sanitize_log_text(text: str) -> str:
    """Scrub filenames, local paths, URLs, and Telegram secrets from log text."""
    if not text:
        return text
    if TOKEN:
        text = text.replace(TOKEN, "<bot-token>")
    if ACCOUNT_API_HASH:
        text = text.replace(ACCOUNT_API_HASH, "<api-hash>")
    with _REDACT_LOCK:
        items = list(_SENSITIVE.items())
    items.sort(key=lambda kv: len(kv[0]), reverse=True)
    for tok, repl in items:
        if len(tok) >= 4 or "/" in tok or "\\" in tok:
            text = text.replace(tok, repl)
        else:
            text = re.sub(rf"(?<![A-Za-z0-9_]){re.escape(tok)}(?![A-Za-z0-9_])", repl, text)
    text = _RE_BOT_TOKEN.sub("bot<redacted>", text)
    text = _RE_RAW_TOKEN.sub("<token>", text)
    text = _RE_URL.sub("<url>", text)
    text = _RE_LINK.sub("<link>", text)
    text = _RE_PIKPAK.sub("pikpak:<redacted>", text)
    text = _RE_BOT_API_PATH.sub("<bot-api-path>", text)
    text = _RE_DOWNLOAD_PATH.sub("<download-path>", text)
    text = _RE_WIN_PATH.sub("<path>", text)
    return text


class RedactingFormatter(logging.Formatter):
    """Formatter that redacts both log messages and full exception tracebacks."""

    def format(self, record: logging.LogRecord) -> str:
        return sanitize_log_text(super().format(record))


def configure_logging() -> None:
    handler = logging.StreamHandler()
    handler.setFormatter(RedactingFormatter("%(asctime)s %(name)s %(message)s"))
    root = logging.getLogger()
    root.handlers.clear()
    root.setLevel(logging.INFO)
    root.addHandler(handler)
    for noisy in ("httpx", "httpcore", "telethon", "telegram"):
        logging.getLogger(noisy).setLevel(logging.WARNING)


def core_token() -> str:
    token = os.environ.get("CRYPTA_ADMIN_TOKEN")
    if token:
        return token
    return Path(TOKEN_FILE).read_text().strip()


async def core(method: str, path: str, body: dict | None = None) -> dict:
    async with httpx.AsyncClient(timeout=30) as client:
        r = await client.request(method, CORE_URL + path, json=body, headers={"Authorization": f"Bearer {core_token()}"})
    data = r.json()
    if r.status_code != 200:
        raise RuntimeError(data.get("error", f"HTTP {r.status_code}"))
    return data


def human(n: float) -> str:
    for unit in ("B", "KB", "MB", "GB"):
        if n < 1024:
            return f"{n:.0f} {unit}" if unit == "B" else f"{n:.1f} {unit}"
        n /= 1024
    return f"{n:.1f} TB"


def h(text) -> str:
    """Escape text for Telegram's HTML parse mode."""
    return _html.escape(str(text), quote=False)


def html_to_plain(text: str) -> str:
    """What an HTML status message reads as without its formatting."""
    return _html.unescape(re.sub(r"<[^>]+>", "", text))


def human_pair(done: float, size: float) -> str:
    """'1.24 / 2.91 GB': both sides in the unit of the total."""
    for unit, scale, digits in (("TB", 1024**4, 2), ("GB", 1024**3, 2), ("MB", 1024**2, 1), ("KB", 1024, 0)):
        if size >= scale:
            return f"{done / scale:.{digits}f} / {size / scale:.{digits}f} {unit}"
    return f"{done:.0f} / {size:.0f} B"


def duration(seconds: float) -> str:
    s = max(int(round(seconds)), 0)
    if s < 60:
        return f"{s}秒"
    if s < 3600:
        return f"{s // 60}分{s % 60}秒" if s % 60 else f"{s // 60}分"
    return f"{s // 3600}小时{s % 3600 // 60}分"


_EIGHTHS = "▏▎▍▌▋▊▉"


def bar(frac: float, width: int = BAR) -> str:
    """A monospace bar with 1/8-cell resolution, e.g. ▕████████▍░░░░░░░░░░░▏."""
    frac = min(max(frac, 0.0), 1.0)
    full, rem = divmod(int(frac * width * 8), 8)
    if full >= width:
        cells = "█" * width
    else:
        cells = "█" * full + (_EIGHTHS[rem - 1] if rem else "")
        cells += "░" * (width - len(cells))
    return f"<code>▕{cells}▏</code>"


def phase_icon(phase: str) -> str:
    if "排队" in phase:
        return "⏳"
    if "上传" in phase:
        return "🔐"
    if "转存" in phase:
        return "📦"
    if "下载" in phase:
        return "⬇️"
    return "🔄"


def phase_step(phase: str) -> str:
    """Where the phase sits in download-then-upload, e.g. ' · 第 1/2 步'."""
    if "排队" in phase:
        return ""
    if "上传" in phase:
        return " · 第 2/2 步"
    if "下载" in phase or "转存" in phase:
        return " · 第 1/2 步"
    return ""


def phase_short(phase: str) -> str:
    if "排队" in phase:
        return "排队"
    if "上传" in phase:
        return "加密上传"
    if "转存" in phase:
        return "转存"
    if "下载" in phase:
        return "下载"
    return phase


def rate_line(done: int, size: int, speed: int) -> str:
    """'1.24 / 2.91 GB · 12.3 MB/s · 剩余 2分18秒'"""
    parts = [human_pair(done, size) if size else human(done)]
    if speed > 0:
        parts.append(f"{human(speed)}/s")
        if size and done < size:
            parts.append(f"剩余 {duration((size - done) / speed)}")
    return " · ".join(parts)


def summary_line(size: int, elapsed: float) -> str:
    """'2.91 GB · 用时 4分12秒 · 平均 11.8 MB/s'"""
    parts = [human(size)] if size else []
    parts.append(f"用时 {duration(elapsed)}")
    if size and elapsed >= 1:
        parts.append(f"平均 {human(size / elapsed)}/s")
    return " · ".join(parts)


def progress(phase: str, name: str, done: int | None, size: int, speed: int = 0, extra: str = "") -> str:
    """The HTML of a progress message: phase and step, name, a bar, the numbers."""
    lines = [f"{phase_icon(phase)} <b>{h(phase)}</b>{phase_step(phase)}", f"📄 {h(name)}"]
    if extra:
        lines.append(f"<i>{h(extra)}</i>")
    if done is None:
        lines.append(f"共 {human(size)}" if size else "进行中")
    elif size:
        frac = min(done / size, 1)
        lines += ["", f"{bar(frac)} <b>{frac * 100:.0f}%</b>", rate_line(min(done, size), size, speed)]
    else:
        lines.append(rate_line(done, 0, speed))
    return "\n".join(lines)


def compact_progress(done: int | None, size: int, speed: int = 0, phase: str = "") -> str:
    """One file's line in a batch message: '▕██████░░░▏ 61% · 下载 · 12.1 MB/s'."""
    label = phase_short(phase) if phase else ""
    if done is None:
        parts = [f"共 {human(size)}" if size else "进行中"]
    elif size:
        frac = min(done / size, 1)
        parts = [f"{bar(frac, BAR_SMALL)} {frac * 100:.0f}%"]
    else:
        parts = [human(done)]
    if label:
        parts.append(label)
    if speed > 0:
        parts.append(f"{human(speed)}/s")
    return " · ".join(parts)


class Status:
    """The bot's one reply to a message, throttled per chat and resilient to timeouts."""

    def __init__(self, reply_to: Message, file_id: str | None = None, message: Message | None = None) -> None:
        self.reply_to = reply_to
        self.message = message
        self.text = message.text if message is not None else None
        self.wanted: str | None = self.text
        self.file_id = file_id
        self._msg_lock = asyncio.Lock()
        self._pacer = chat_pacer(reply_to.chat_id)

    def _log_warn(self, msg: str, *args) -> None:
        if self.file_id:
            log.warning("file=%s " + msg, self.file_id, *args)
        else:
            log.warning(msg, *args)

    async def _reply(self, text: str) -> Message:
        """Send text as HTML; if Telegram rejects the markup, send it as plain text."""
        try:
            return await self.reply_to.reply_text(text, parse_mode="HTML", allow_sending_without_reply=True)
        except BadRequest as e:
            if "entit" not in str(e).lower():
                raise
            self._log_warn("status markup rejected, sending plain text: %s", e)
            return await self.reply_to.reply_text(html_to_plain(text), allow_sending_without_reply=True)

    async def _edit(self, text: str) -> None:
        try:
            await self.message.edit_text(text, parse_mode="HTML")
        except BadRequest as e:
            if "entit" not in str(e).lower():
                raise
            self._log_warn("status markup rejected, editing as plain text: %s", e)
            await self.message.edit_text(html_to_plain(text))

    async def _send_with_retry(self, text: str, attempts: int = 4) -> Message | None:
        for attempt in range(attempts):
            async with self._pacer.lock:
                wait = max(self._pacer.flood_until, self._pacer.next_at) - time.monotonic()
                if wait > 0:
                    await asyncio.sleep(wait)
                try:
                    msg = await self._reply(text)
                    self._pacer.next_at = time.monotonic() + SEND_GAP
                    return msg
                except RetryAfter as e:
                    delay = e.retry_after.total_seconds() if hasattr(e.retry_after, "total_seconds") else float(e.retry_after)
                    self._pacer.flood_until = max(self._pacer.flood_until, time.monotonic() + delay + 0.5)
                except TimedOut:
                    # With a 30s read_timeout, TDLib may still deliver the reply once
                    # throttling clears; avoid sending duplicate initial replies on timeout.
                    self._pacer.flood_until = max(self._pacer.flood_until, time.monotonic() + 2.0 * (attempt + 1))
                    if attempt >= 1:
                        self._log_warn("could not send status message: Timed out")
                        return None
                except Exception as e:
                    self._log_warn("could not send status message: %s", e)
                    return None
        self._log_warn("could not send status message: Timed out after retries")
        return None

    async def send_initial(self, text: str) -> None:
        async with self._msg_lock:
            if self.wanted is None:
                self.wanted = text
            if self.message is not None:
                return
            to_send = self.wanted
            msg = await self._send_with_retry(to_send, attempts=4)
            if msg is not None:
                self.message = msg
                self.text = to_send

    async def repost(self, text: str, reply_to: Message) -> bool:
        """Send text as a new reply at the bottom of the chat, then delete the old message."""
        async with self._msg_lock:
            old, previous = self.message, self.reply_to
            self.reply_to = reply_to
            msg = await self._send_with_retry(text, attempts=2)
            if msg is None:
                self.reply_to = previous
                return False
            self.message, self.text, self.wanted = msg, text, text
        if old is not None:
            await delete_message(old)
        return True

    async def show(self, text: str, final: bool = False) -> None:
        self.wanted = text
        if text == self.text and self.message is not None:
            return
        if not final:
            now = time.monotonic()
            if (
                self.message is None
                or now < self._pacer.flood_until
                or now < self._pacer.next_edit_at
                or self._pacer.lock.locked()
                or self._msg_lock.locked()
            ):
                return
            async with self._msg_lock:
                if self.message is None or text == self.text:
                    return
                async with self._pacer.lock:
                    now = time.monotonic()
                    if now < self._pacer.flood_until or now < self._pacer.next_edit_at:
                        return
                    try:
                        await self._edit(text)
                        self.text = text
                        now = time.monotonic()
                        self._pacer.next_at = now + SEND_GAP
                        self._pacer.next_edit_at = now + edit_gap(self.reply_to.chat_id)
                    except RetryAfter as e:
                        delay = e.retry_after.total_seconds() if hasattr(e.retry_after, "total_seconds") else float(e.retry_after)
                        self._pacer.flood_until = max(self._pacer.flood_until, time.monotonic() + delay + 0.5)
                    except BadRequest as e:
                        if "not modified" in str(e).lower():
                            self.text = text
                        else:
                            self._log_warn("could not update the progress message: %s", e)
                    except TimedOut:
                        self._pacer.flood_until = max(self._pacer.flood_until, time.monotonic() + 3.0)
                    except Exception as e:
                        self._log_warn("could not update the progress message: %s", e)
            return

        # Final status must arrive even after flood waits or if initial reply was never sent.
        async with self._msg_lock:
            if self.message is None:
                msg = await self._send_with_retry(text, attempts=5)
                if msg is not None:
                    self.message = msg
                    self.text = text
                return
            if text == self.text:
                return
            for attempt in range(5):
                async with self._pacer.lock:
                    wait = max(self._pacer.flood_until, self._pacer.next_at) - time.monotonic()
                    if wait > 0:
                        await asyncio.sleep(wait)
                    try:
                        await self._edit(text)
                        self.text = text
                        self._pacer.next_at = time.monotonic() + SEND_GAP
                        return
                    except RetryAfter as e:
                        delay = e.retry_after.total_seconds() if hasattr(e.retry_after, "total_seconds") else float(e.retry_after)
                        self._pacer.flood_until = max(self._pacer.flood_until, time.monotonic() + delay + 0.5)
                    except BadRequest as e:
                        if "not modified" in str(e).lower():
                            self.text = text
                            return
                        self._log_warn("could not update final status: %s", e)
                        return
                    except TimedOut:
                        self._pacer.flood_until = max(self._pacer.flood_until, time.monotonic() + 2.0 * (attempt + 1))
                    except Exception as e:
                        self._log_warn("could not update final status: %s", e)
                        return
            self._log_warn("could not update final status: Timed out after retries")


def shorten_name(name: str, limit: int = 36) -> str:
    if len(name) <= limit:
        return name
    head = max(limit - 12, 8)
    return f"{name[:head]}…{name[-10:]}"


def low_disk_hint() -> str:
    """Return a user-facing hint when staging or Bot API storage is nearly full."""
    for path in (API_DIR, DOWNLOADS):
        try:
            if path.exists() and shutil.disk_usage(path).free < 256 * 1024 * 1024:
                return "（服务器磁盘剩余空间不足，请先清理空间或确认已开启 TELEGRAM_LOCAL_MODE=1）"
        except OSError:
            pass
    return ""


TERMINAL = ("done", "failed", "canceled")


class BoardEntry:
    """Live state of one transfer tracked inside a ChatBoard."""

    def __init__(self, key: str, name: str, size: int = 0) -> None:
        self.key = key
        self.name = name
        self.size = size
        self.created_at = time.monotonic()
        self.ended_at: float | None = None
        self.state = "queued"  # queued | active | paused | done | failed | canceled
        self.phase = "排队中"
        self.done: int | None = None
        self.speed: int = 0
        self.shared_total: tuple[int, int, int, int] | None = None  # (count, got, total, speed)
        self.remote: str = ""
        self.error: str = ""
        self.note: str = ""
        self.follow_core = False
        self.stage: Path | None = None
        self.source: Message | None = None  # the user's message the file came from

    @property
    def state(self) -> str:
        return self._state

    @state.setter
    def state(self, value: str) -> None:
        # Stamp when the transfer ended, for "用时" and "平均" in the final message.
        self._state = value
        if value in TERMINAL:
            if self.ended_at is None:
                self.ended_at = time.monotonic()
        else:
            self.ended_at = None

    @property
    def is_terminal(self) -> bool:
        return self.state in TERMINAL

    @property
    def elapsed(self) -> float:
        return (self.ended_at or time.monotonic()) - self.created_at

    def fraction(self) -> float | None:
        """How far along both steps (fetch, then encrypt and upload) it is, 0..1; None if unknown."""
        if self.state == "done":
            return 1.0
        if not self.size or self.state not in ("queued", "active"):
            return None
        if self.state == "queued":
            return 0.5 if "上传" in self.phase else 0.0
        if self.shared_total is not None:
            _, got, tot, _ = self.shared_total
            step = min(got / tot, 1) if tot else 0.0
        else:
            step = min((self.done or 0) / self.size, 1)
        if "上传" in self.phase:
            return 0.5 + step / 2
        if "转存" in self.phase:
            return 0.5
        return step / 2


class ChatBoard:
    """Merges concurrent/batch transfers in one chat into a single 1Hz live message."""

    def __init__(self, chat_id: int, reply_to: Message, status: Status | None = None) -> None:
        self.chat_id = chat_id
        self.status = status if status is not None else Status(reply_to)
        self.entries: list[BoardEntry] = []
        self._by_key: dict[str, BoardEntry] = {}
        self.sealed = False
        self._task: asyncio.Task | None = None
        self._wake = asyncio.Event()
        self.latest: Message = reply_to  # the newest user message that fed this board
        self._reposted_at = 0.0
        self._deleted: set[int] = set()  # source messages already deleted
        self._can_delete = True

    def saw(self, msg: Message) -> None:
        """Note a user message that fed the board, to keep the board below it."""
        mid, latest = getattr(msg, "message_id", None), getattr(self.latest, "message_id", None)
        if isinstance(mid, int) and (not isinstance(latest, int) or mid > latest):
            self.latest = msg
            self._wake.set()

    def add(self, key: str, name: str, size: int = 0, phase: str = "排队中", source: Message | None = None) -> BoardEntry:
        existing = self._by_key.get(key)
        if existing is not None:
            return existing
        entry = BoardEntry(key, name, size=size)
        entry.phase = phase
        entry.source = source
        if source is not None:
            self.saw(source)
        self.entries.append(entry)
        self._by_key[key] = entry
        if len(self.entries) == 1:
            self.status.file_id = key
        else:
            self.status.file_id = None
        self._wake.set()
        return entry

    def notify(self) -> None:
        self._wake.set()

    def ensure_running(self, create_task) -> None:
        if self._task is None or self._task.done():
            self._task = create_task(self.run())

    def all_terminal(self) -> bool:
        return bool(self.entries) and all(e.is_terminal for e in self.entries)

    def _render_single(self, e: BoardEntry) -> str:
        note = h(e.note.strip()) if e.note.strip() else ""
        tail = f"\n\n{note}" if note else ""
        name = f"📄 {h(e.name)}"
        if e.state == "done":
            return f"✅ <b>已加密保存</b>\n{name}\n📁 <code>/{h(e.remote)}</code>\n{summary_line(e.size, e.elapsed)}{tail}"
        if e.state == "failed":
            return f"❌ <b>失败</b>\n{name}\n{h(e.error or '未知错误')}{tail}"
        if e.state == "canceled":
            return f"🚫 <b>已取消</b>\n{name}{tail}"
        if e.state == "paused":
            return f"⏸️ <b>已暂停</b>\n{name}"
        if e.state == "queued":
            return f"{phase_icon(e.phase)} <b>{h(e.phase)}</b>\n{name}"
        if e.shared_total is not None:
            count, got, total, spd = e.shared_total
            return progress(e.phase, e.name, min(got, total or got), total, spd, extra=f"{count} 个文件同时下载，下面是合计进度")
        return progress(e.phase, e.name, e.done, e.size, e.speed)

    def render(self) -> str:
        """The HTML of the board's one message."""
        if not self.entries:
            return "⏳ 处理中…"
        if len(self.entries) == 1:
            return self._render_single(self.entries[0])

        active = [e for e in self.entries if e.state == "active"]
        queued = [e for e in self.entries if e.state == "queued"]
        paused = [e for e in self.entries if e.state == "paused"]
        done = [e for e in self.entries if e.state == "done"]
        failed = [e for e in self.entries if e.state == "failed"]
        canceled = [e for e in self.entries if e.state == "canceled"]
        total_n = len(self.entries)
        finished_all = not active and not queued and not paused

        lines: list[str] = []
        if finished_all:
            if not failed and not canceled:
                lines.append(f"✅ <b>全部完成</b> · 共 {total_n} 个文件")
            else:
                parts = [f"共 {total_n} 个", f"完成 {len(done)}"]
                if failed:
                    parts.append(f"失败 {len(failed)}")
                if canceled:
                    parts.append(f"取消 {len(canceled)}")
                lines.append(f"📦 <b>传输结束</b> · {' · '.join(parts)}")
            start = min(e.created_at for e in self.entries)
            end = max((e.ended_at or time.monotonic()) for e in self.entries)
            lines.append(summary_line(sum(e.size for e in done), end - start))
        else:
            lines.append(f"📦 <b>批量传输</b> · 已完成 {len(done)}/{total_n}")
            weighted = [(f, e.size) for e in self.entries if (f := e.fraction()) is not None]
            weight = sum(s for _, s in weighted)
            if weight:
                frac = sum(f * s for f, s in weighted) / weight
                lines.append(f"{bar(frac)} <b>{frac * 100:.0f}%</b>")
                speed = sum(e.speed for e in active if e.shared_total is None)
                shared = next((e.shared_total for e in active if e.shared_total is not None), None)
                if shared is not None:
                    speed += shared[3]
                if speed > 0:
                    # Each file is moved twice (fetched, then uploaded), hence the 2.
                    remaining = sum((1 - f) * 2 * s for f, s in weighted)
                    lines.append(f"{human(speed)}/s · 剩余约 {duration(remaining / speed)}")

        if active:
            lines.append("")
            shown_shared = False
            max_active = 10
            for e in active[:max_active]:
                lines.append(f"{phase_icon(e.phase)} {h(shorten_name(e.name, 40))}")
                if e.shared_total is not None:
                    if not shown_shared:
                        count, got, tot, spd = e.shared_total
                        lines.append(f"{compact_progress(min(got, tot or got), tot, spd, e.phase)} · {count} 个合计")
                        shown_shared = True
                    else:
                        lines.append(f"共 {human(e.size)}" if e.size else "下载中")
                else:
                    lines.append(compact_progress(e.done, e.size, e.speed, e.phase))
            if len(active) > max_active:
                lines.append(f"… 另有 {len(active) - max_active} 个进行中")

        if not finished_all:
            counts = []
            if queued:
                counts.append(f"⏳ 排队 {len(queued)}")
            if paused:
                counts.append(f"⏸️ 暂停 {len(paused)}")
            if failed:
                counts.append(f"❌ 失败 {len(failed)}")
            if canceled:
                counts.append(f"🚫 取消 {len(canceled)}")
            if counts:
                lines.append("")
                lines.append("　".join(counts))

        if failed:
            lines.append("")
            max_failed = 8
            for e in failed[:max_failed]:
                err = (e.error or "未知错误").splitlines()[0][:80]
                lines.append(f"❌ {h(shorten_name(e.name, 30))} — {h(err)}")
            if len(failed) > max_failed:
                lines.append(f"❌ … 另有 {len(failed) - max_failed} 个失败")

        if canceled:
            names = "、".join(h(shorten_name(e.name, 24)) for e in canceled[:3])
            suffix = " 等" if len(canceled) > 3 else ""
            lines.append(f"\n🚫 已取消：{names}{suffix}")

        notes = []
        for e in self.entries:
            n = e.note.strip()
            if n and n not in notes:
                notes.append(n)
        note_text = "\n".join(h(n) for n in notes)

        if done:
            # An expandable quote: a few lines show, the rest open on tap.
            # While running, the newest files come first so they stay visible.
            items = done if finished_all else list(reversed(done))
            used = sum(len(x) + 1 for x in lines) + len(note_text) + 80
            shown: list[str] = []
            for e in items:
                item = f"<code>/{h(e.remote or e.name)}</code>"
                if used + len(item) + 1 > MAX_BOARD_CHARS:
                    break
                shown.append(item)
                used += len(item) + 1
            if len(shown) < len(done):
                shown.append(f"… 另有 {len(done) - len(shown)} 个已加密保存")
            lines.append("")
            lines.append("<blockquote expandable>" + "\n".join([f"✅ 已完成 {len(done)} 个", *shown]) + "</blockquote>")

        if note_text:
            lines.append("")
            lines.append(note_text)

        text = "\n".join(lines)
        if len(html_to_plain(text)) > 4000:
            # Cutting the markup could leave a tag open; send it plain instead.
            text = h(html_to_plain(text)[:3990].rstrip()) + "\n…"
        return text

    async def _poll_core(self) -> None:
        watching = [e for e in self.entries if e.follow_core and not e.is_terminal]
        if not watching:
            return
        try:
            jobs = (await core("GET", "/api/transfers"))["transfers"]
        except Exception as e:  # core restarting: try again next tick
            log.warning("core unreachable while polling %d transfers: %s", len(watching), e)
            return
        by_id = {j["id"]: j for j in jobs}
        phases = {"downloading": "下载到服务器", "uploading": "加密上传", "saving": "转存到百度网盘", "offline": "百度网盘离线下载"}
        for entry in watching:
            cur = by_id.get(entry.key)
            if cur is None:
                entry.state = "canceled"
                entry.follow_core = False
                self._cleanup_stage(entry)
                continue
            name = cur.get("name") or entry.name or "文件"
            entry.name = name
            register_sensitive(name, entry.key)
            if cur.get("remote"):
                register_sensitive(cur["remote"], entry.key)
            st = cur["state"]
            # A Baidu job ends when its files are on the server: follow the
            # uploads it queued for them instead.
            kids = [j for j in jobs if j.get("parent") == entry.key] if st == "done" and cur.get("kind") == "baidu" else []
            if kids:
                self._follow_children(entry, kids)
                continue
            if st == "done":
                log.info("file=%s transfer completed state=done", entry.key)
                entry.state = "done"
                entry.remote = cur.get("remote", "")
                entry.follow_core = False
                self._cleanup_stage(entry)
            elif st == "failed":
                log.warning("file=%s transfer completed state=failed", entry.key)
                entry.state = "failed"
                entry.error = cur.get("error", "")
                entry.follow_core = False
                self._cleanup_stage(entry)
            elif st == "canceled":
                log.info("file=%s transfer completed state=canceled", entry.key)
                entry.state = "canceled"
                entry.follow_core = False
                self._cleanup_stage(entry)
            elif st == "paused":
                entry.state = "paused"
                entry.phase = "已暂停"
            elif st == "queued":
                entry.state = "queued"
                entry.phase = "排队下载" if cur.get("kind") == "baidu" else "排队上传"
                entry.done = None
                entry.speed = 0
            else:
                entry.state = "active"
                entry.phase = phases.get(cur.get("phase"), "处理中")
                entry.done = cur.get("done", 0)
                entry.size = cur.get("size", entry.size)
                entry.speed = cur.get("speed", 0)
                entry.shared_total = None

    def _follow_children(self, entry: BoardEntry, kids: list[dict]) -> None:
        """Replace the entry of a finished Baidu job with one per upload it queued."""
        first, rest = kids[0], kids[1:]
        self._by_key.pop(entry.key, None)
        if self.status.file_id == entry.key:
            self.status.file_id = first["id"]
        entry.key = first["id"]
        self._by_key[entry.key] = entry
        entry.name = first.get("name") or entry.name
        entry.size = first.get("size", 0)
        entry.state, entry.phase, entry.done, entry.speed = "queued", "排队上传", None, 0
        for kid in rest:
            e = self.add(kid["id"], kid.get("name") or "文件", size=kid.get("size", 0), phase="排队上传", source=entry.source)
            e.created_at = entry.created_at
            e.follow_core = True

    @staticmethod
    def _cleanup_stage(entry: BoardEntry) -> None:
        if entry.stage is not None:
            try:
                entry.stage.rmdir()
            except OSError:
                pass
            entry.stage = None

    def _buried(self) -> bool:
        """Whether a newer user message sits below the board's message."""
        mid = getattr(self.status.message, "message_id", None)
        latest = getattr(self.latest, "message_id", None)
        return isinstance(mid, int) and isinstance(latest, int) and latest > mid

    async def _publish(self, final: bool = False) -> None:
        """Show the board: edit it in place, or send it anew below newer messages."""
        text = self.render()
        if self.status.message is None and not final:
            await self.status.send_initial(text)
            return
        # A move costs two calls (send, delete): in a group space them like two edits.
        gap = max(REPOST_GAP, 2 * edit_gap(self.chat_id))
        if self._buried() and (final or time.monotonic() - self._reposted_at >= gap):
            self._reposted_at = time.monotonic()
            if await self.status.repost(text, self.latest):
                return
        await self.status.show(text, final=final)

    async def _delete_saved_sources(self) -> None:
        """Delete each user message whose files are all saved to Drive."""
        if not DELETE_SOURCE or not self._can_delete:
            return
        by_message: dict[int, list[BoardEntry]] = {}
        for e in self.entries:
            mid = getattr(e.source, "message_id", None)
            if isinstance(mid, int) and mid not in self._deleted:
                by_message.setdefault(mid, []).append(e)
        for mid, entries in by_message.items():
            if not all(e.state == "done" for e in entries):
                continue  # a failed file keeps its message, to send it again
            self._deleted.add(mid)
            if not await delete_message(entries[0].source) and self.chat_id < 0:
                # Most likely not an admin here: stop trying for this batch.
                self._can_delete = False
                return

    async def run(self) -> None:
        # Briefly coalesce rapid bursts (e.g. forwarding 20 files at once) so
        # the very first message already reflects the whole batch.
        if BOARD_COALESCE > 0 and self.status.message is None:
            deadline = time.monotonic() + BOARD_COALESCE
            while not self.all_terminal():
                rem = deadline - time.monotonic()
                if rem <= 0:
                    break
                self._wake.clear()
                try:
                    await asyncio.wait_for(self._wake.wait(), timeout=rem)
                except asyncio.TimeoutError:
                    break

        await self._poll_core()
        await self._delete_saved_sources()
        if self.all_terminal():
            self._seal()
            await self._publish(final=True)
            return

        await self._publish()

        while True:
            self._wake.clear()
            if not self.all_terminal():
                try:
                    await asyncio.wait_for(self._wake.wait(), timeout=INTERVAL)
                except asyncio.TimeoutError:
                    pass
                # Even when woken by an entry completing mid-interval, avoid
                # hammering edit_text unless the entire batch just finished.
                if not self.all_terminal():
                    await asyncio.sleep(0.05)

            await self._poll_core()
            await self._delete_saved_sources()
            if self.all_terminal():
                self._seal()
                await self._publish(final=True)
                return

            await self._publish()

    def _seal(self) -> None:
        self.sealed = True
        if _active_boards.get(self.chat_id) is self:
            _active_boards.pop(self.chat_id, None)


_active_boards: dict[int, ChatBoard] = {}


def get_chat_board(reply_to: Message, adopt_status: Status | None = None) -> ChatBoard:
    chat_id = reply_to.chat_id
    board = _active_boards.get(chat_id)
    if board is None or board.sealed:
        board = ChatBoard(chat_id, reply_to, status=adopt_status)
        _active_boards[chat_id] = board
    else:
        board.saw(reply_to)
    return board


async def follow(status: Status, job: dict, note: str = "", stage: Path | None = None) -> None:
    """Keep the bot's reply up to date, once a second, until the job ends.

    stage is the folder the job's file was put in; the core deletes the
    file after the upload and the folder goes once it is empty.
    """
    file_id = job["id"]
    status.file_id = file_id
    phases = {"downloading": "下载到服务器", "uploading": "加密上传"}
    while True:
        await asyncio.sleep(INTERVAL)
        try:
            jobs = (await core("GET", "/api/transfers"))["transfers"]
        except Exception as e:  # core restarting: try again
            log.warning("file=%s core unreachable: %s", file_id, e)
            continue
        cur = next((j for j in jobs if j["id"] == file_id), None)
        if cur is None:
            return
        name = cur.get("name") or job.get("name") or "文件"
        register_sensitive(name, file_id)
        if cur.get("remote"):
            register_sensitive(cur["remote"], file_id)
        if cur["state"] == "done":
            log.info("file=%s transfer completed state=done", file_id)
            await status.show(f"✅ <b>已加密保存</b>\n📄 {h(name)}\n📁 <code>/{h(cur['remote'])}</code>{h(note)}", final=True)
        elif cur["state"] == "failed":
            log.warning("file=%s transfer completed state=failed", file_id)
            await status.show(f"❌ <b>失败</b>\n📄 {h(name)}\n{h(cur.get('error', ''))}{h(note)}", final=True)
        elif cur["state"] == "canceled":
            log.info("file=%s transfer completed state=canceled", file_id)
            await status.show(f"🚫 <b>已取消</b>\n📄 {h(name)}{h(note)}", final=True)
        elif cur["state"] == "paused":
            await status.show(f"⏸️ <b>已暂停</b>\n📄 {h(name)}")
        elif cur["state"] == "queued":
            await status.show(f"⏳ <b>排队中</b>\n📄 {h(name)}")
        else:
            await status.show(progress(phases.get(cur.get("phase"), "处理中"), name, cur["done"], cur.get("size", 0), cur.get("speed", 0)))
        if cur["state"] in ("done", "failed", "canceled"):
            if stage is not None:
                try:
                    stage.rmdir()
                except OSError:
                    pass
            return


def temp_bytes() -> int | None:
    try:
        return sum(f.stat().st_size for f in (API_DIR / TOKEN / "temp").iterdir() if f.is_file())
    except OSError:
        return None


def fetched() -> int | None:
    """Bytes of the files the local Bot API server is fetching right now.

    The server answers getFile only once it has the whole file; until then
    the growing file sits in its temp folder. With several files on the way
    the folder does not tell them apart: the figure is that of all of them.
    """
    got = temp_bytes()
    return None if got is None else max(got - leftover, 0)


def shared_fetch_snapshot(got: int) -> tuple[int, int, int, int]:
    """Aggregate (file_count, got_bytes, total_bytes, speed) across concurrent Bot API downloads."""
    now = time.monotonic()
    if now - pace["at"] >= INTERVAL:
        if pace["at"]:
            pace["speed"] = int(max(got - pace["bytes"], 0) / (now - pace["at"]))
        pace["at"], pace["bytes"] = now, got
    files = dict(waiting.values())
    total = sum(files.values())
    return len(files), got, total, pace["speed"]


def together(phase: str, name: str, got: int) -> str:
    """The progress message while several files are fetched at once."""
    count, got, total, speed = shared_fetch_snapshot(got)
    lines = progress(phase, name, min(got, total or got), total, speed).split("\n")
    lines.insert(2, f"<i>{count} 个文件同时下载，下面是合计进度</i>")
    return "\n".join(lines)


def allowed(update: Update) -> bool:
    return bool(update.effective_user) and update.effective_user.id in ALLOWED


async def start(update: Update, context: ContextTypes.DEFAULT_TYPE) -> None:
    uid = update.effective_user.id
    if not allowed(update):
        await update.message.reply_text(f"你的 Telegram 用户 ID 是 {uid}。把它加入 TELEGRAM_ALLOWED_USERS 后重启即可使用。")
        return
    await update.message.reply_text(
        "把文件、照片、视频或下载链接发给我，我会加密后存进 Google Drive。\n"
        "不能转发的消息：先用 /login 登录你的 Telegram 账号，再把消息链接发给我。/logout 退出登录。"
    )


async def account(uid: int) -> TelegramClient:
    """The Telegram account of a bot user, connected; logged in or not."""
    if not ACCOUNT_API_ID or not ACCOUNT_API_HASH:
        raise RuntimeError("服务器没有配置 TELEGRAM_API_ID 和 TELEGRAM_API_HASH")
    client = accounts.get(uid)
    if client is None:
        SESSIONS.mkdir(parents=True, exist_ok=True)
        SESSIONS.chmod(0o700)
        client = accounts[uid] = TelegramClient(str(SESSIONS / str(uid)), ACCOUNT_API_ID, ACCOUNT_API_HASH)
    if not client.is_connected():
        await client.connect()
    return client


async def login(update: Update, context: ContextTypes.DEFAULT_TYPE) -> None:
    if not allowed(update):
        return
    uid, msg = update.effective_user.id, update.effective_message
    if update.effective_chat.type != "private":  # a group would read the code and the password
        await msg.reply_text("登录只能在和我的私聊里进行。")
        return
    try:
        client = await account(uid)
        if await client.is_user_authorized():
            me = await client.get_me()
            await msg.reply_text(f"已经登录：{me.first_name}（+{me.phone}）。/logout 退出登录。")
            return
    except Exception as e:
        await msg.reply_text(f"❌ 登录不可用：{e}")
        return
    logins[uid] = {"step": "phone"}
    await msg.reply_text("发来你的手机号，带国家区号，例如 +8613800000000。/cancel 取消。")


async def logout(update: Update, context: ContextTypes.DEFAULT_TYPE) -> None:
    if not allowed(update):
        return
    uid, msg = update.effective_user.id, update.effective_message
    logins.pop(uid, None)
    try:
        client = await account(uid)
        if await client.is_user_authorized():
            await client.log_out()  # also deletes the saved login
        else:
            await client.disconnect()
        accounts.pop(uid, None)
        await msg.reply_text("已退出登录。")
    except Exception as e:
        await msg.reply_text(f"❌ 退出失败：{e}")


async def cancel(update: Update, context: ContextTypes.DEFAULT_TYPE) -> None:
    if allowed(update) and logins.pop(update.effective_user.id, None):
        await update.effective_message.reply_text("已取消登录。")


async def login_step(msg: Message, uid: int) -> None:
    """One answer of a login under way: the phone, then the code, then the password."""
    state, text = logins[uid], (msg.text or "").strip()
    try:
        client = await account(uid)
        if state["step"] == "phone":
            phone = "+" + re.sub(r"\D", "", text)
            sent = await client.send_code_request(phone)
            state.update(step="code", phone=phone, hash=sent.phone_code_hash)
            await msg.reply_text(
                "验证码已发到你的 Telegram。数字之间加空格再发给我，例如 1 2 3 4 5："
                "原样发出的验证码会被 Telegram 立即作废。"
            )
            return
        if state["step"] == "code":
            if not re.search(r"\d", text):
                await msg.reply_text("发来验证码，数字之间加空格。/cancel 取消。")
                return
            try:
                await client.sign_in(state["phone"], re.sub(r"\D", "", text), phone_code_hash=state["hash"])
            except errors.SessionPasswordNeededError:
                state["step"] = "password"
                await msg.reply_text("这个账号开了两步验证，发来密码。我读完就删掉这条消息。")
                return
        else:
            try:
                await msg.delete()
            except Exception as e:
                log.warning("could not delete the password message: %s", e)
            await client.sign_in(password=msg.text or "")
        del logins[uid]
        me = await client.get_me()
        await msg.reply_text(f"✅ 已登录：{me.first_name}。现在把消息链接发给我就能下载。")
    except (errors.PhoneCodeInvalidError, errors.PasswordHashInvalidError):
        await msg.reply_text("不对，再发一次。/cancel 取消。")
    except errors.PhoneCodeExpiredError:
        logins[uid] = {"step": "phone"}
        await msg.reply_text("验证码已失效（原样发出的验证码会被作废）。重新发手机号，再把新验证码隔开发。")
    except Exception as e:
        logins.pop(uid, None)
        await msg.reply_text(f"❌ 登录失败：{e}\n/login 重新开始。")


async def on_link(msg: Message, context: ContextTypes.DEFAULT_TYPE, uid: int, link: re.Match) -> None:
    """Fetch the file of the linked message, or every file of its album."""
    link_id = str(uuid.uuid4())
    register_sensitive(link[0], link_id)
    has_board = (msg.chat_id in _active_boards) and not _active_boards[msg.chat_id].sealed
    status = Status(msg)
    if not has_board:
        await status.send_initial(f"🔎 正在读取消息：{h(link[0])}")
    try:
        client = await account(uid)
        if not await client.is_user_authorized():
            await status.show("要下载消息链接，先用 /login 登录你的 Telegram 账号。", final=True)
            return
        chat = int(f"-100{link[1]}") if link[1] else link[2]
        number = int(link[3])
        try:
            await client.get_input_entity(chat)
        except ValueError:  # a private chat this login has not met yet
            await client.get_dialogs()
        if comment := re.search(r"(?:^|&)comment=(\d+)", link[4] or ""):
            # The comment is a message of the group where the post is discussed.
            thread = await client(GetDiscussionMessageRequest(peer=chat, msg_id=number))
            chat, number = thread.messages[0].peer_id, int(comment[1])
        first = await client.get_messages(chat, ids=number)
        found = [first] if first else []
        if first and first.grouped_id and "single" not in (link[4] or ""):
            near = await client.get_messages(chat, ids=list(range(max(number - 9, 1), number + 10)))
            found = [m for m in near if m and m.grouped_id == first.grouped_id]
        found = [m for m in found if m.file]
    except Exception as e:
        log.exception("link=%s read failed", link_id)
        await status.show(f"❌ 读取失败：{h(e)}", final=True)
        return
    if not found:
        log.info("link=%s resolved files=0", link_id)
        await status.show("找不到这条消息，或者里面没有文件（登录的账号要能看到它）。", final=True)
        return
    log.info("link=%s resolved files=%d", link_id, len(found))
    adopt = status if status.message is not None else None
    for i, m in enumerate(found):
        context.application.create_task(fetch(client, m, msg, context, adopt_status=adopt if i == 0 else None))


def _optional_error_types(module: object, *names: str) -> tuple[type[BaseException], ...]:
    out: list[type[BaseException]] = []
    for name in names:
        cls = getattr(module, name, None)
        if isinstance(cls, type) and issubclass(cls, BaseException):
            out.append(cls)
    return tuple(out)


def is_file_reference_expired(exc: BaseException) -> bool:
    cls = getattr(errors, "FileReferenceExpiredError", None)
    if isinstance(cls, type) and issubclass(cls, BaseException) and isinstance(exc, cls):
        return True
    return "file reference" in str(exc).lower()


def download_retry_delay(exc: BaseException, attempt: int) -> float | None:
    """Return backoff seconds if a Telegram download error is transient and retryable."""
    if attempt > DOWNLOAD_RETRIES or isinstance(exc, asyncio.CancelledError):
        return None
    backoff = min(DOWNLOAD_RETRY_DELAY * (2 ** (attempt - 1)), DOWNLOAD_RETRY_MAX_DELAY)
    if isinstance(exc, RetryAfter):
        return max(float(getattr(exc, "retry_after", 0)) + 1.0, backoff)
    flood_types = _optional_error_types(errors, "FloodWaitError")
    if flood_types and isinstance(exc, flood_types):
        return max(float(getattr(exc, "seconds", 0)) + 1.0, backoff)
    if isinstance(exc, BadRequest):
        low = str(exc).lower()
        if "too big" in low:
            return None
        if any(m in low for m in ("temporarily unavailable", "wrong file_id", "file reference", "try again")):
            return backoff
        return None
    if isinstance(exc, (TimedOut, NetworkError, TimeoutError, ConnectionError)):
        return backoff
    httpx_transport = _optional_error_types(httpx, "TransportError")
    if httpx_transport and isinstance(exc, httpx_transport):
        return backoff
    telethon_transient = _optional_error_types(
        errors,
        "FileReferenceExpiredError",
        "ServerError",
        "TimedOutError",
        "RpcCallFailError",
    )
    if telethon_transient and isinstance(exc, telethon_transient):
        return backoff
    return None


async def fetch(client: TelegramClient, m, msg: Message, context: ContextTypes.DEFAULT_TYPE, adopt_status: Status | None = None) -> None:
    """Download one message's file with the account and hand it to the core."""
    name = Path(m.file.name or f"telegram-{m.chat_id}-{m.id}{m.file.ext or ''}".replace("--", "-")).name
    size = m.file.size or 0
    try:
        job = await core("POST", "/api/transfers", {"kind": "upload", "pending": True, "queued": True, "name": name, "remote": REMOTE_DIR, "size": size})
    except Exception as e:
        fallback_id = str(uuid.uuid4())
        register_sensitive(name, fallback_id)
        log.warning("file=%s failed to register telegram-link transfer: %s", fallback_id, e)
        board = get_chat_board(msg, adopt_status=adopt_status)
        entry = board.add(fallback_id, name, size=size, source=msg)
        entry.state = "failed"
        entry.error = str(e)
        board.ensure_running(context.application.create_task)
        board.notify()
        return
    file_id = job["id"]
    register_sensitive(name, file_id)
    log.info("file=%s received kind=telegram-link size=%d", file_id, size)
    board = get_chat_board(msg, adopt_status=adopt_status)
    entry = board.add(file_id, name, size=size, phase="排队中", source=msg)
    board.ensure_running(context.application.create_task)
    # Stage under an opaque UUID path so local errors and ffmpeg logs never leak the filename.
    target_dir = DOWNLOADS / "telegram" / file_id
    target = target_dir / "file"
    seen = {"done": 0, "phase": "从 Telegram 下载", "canceled": False}
    download = asyncio.current_task()

    async with link_sem():
        try:
            cur = await core("POST", f"/api/transfers/{file_id}/progress", {"done": 0, "size": size})
            if cur["state"] == "canceled":
                log.info("file=%s canceled kind=telegram-link", file_id)
                entry.state = "canceled"
                board.notify()
                return
        except Exception as e:
            log.warning("file=%s progress not reported: %s", file_id, e)

        entry.state = "active"
        entry.phase = "从 Telegram 下载"
        entry.done = 0

        async def watch() -> None:
            while True:
                try:
                    cur = await core("POST", f"/api/transfers/{file_id}/progress", {"done": seen["done"], "size": size})
                    entry.state = "active"
                    entry.phase = seen["phase"]
                    entry.done = seen["done"]
                    entry.size = size
                    entry.speed = cur.get("speed", 0)
                    if cur["state"] == "canceled":
                        seen["canceled"] = True
                        download.cancel()
                        return
                except Exception as e:
                    log.warning("file=%s progress not reported: %s", file_id, e)
                await asyncio.sleep(INTERVAL)

        watcher = context.application.create_task(watch())
        try:
            target_dir.mkdir(parents=True, exist_ok=True)
            cur_msg = m
            max_attempts = 1 + DOWNLOAD_RETRIES
            for attempt in range(1, max_attempts + 1):
                if seen["canceled"]:
                    raise asyncio.CancelledError
                seen["phase"] = "从 Telegram 下载"
                seen["done"] = 0
                entry.phase = seen["phase"]
                try:
                    # Writing to an open file object prevents Telethon from appending extensions or renaming.
                    with target.open("wb") as fp:
                        saved = await client.download_media(cur_msg, file=fp, progress_callback=lambda done, total: seen.update(done=done))
                    if not saved:
                        raise RuntimeError("这条消息的文件下载不了")
                    break
                except Exception as e:
                    if seen["canceled"]:
                        raise
                    delay = download_retry_delay(e, attempt)
                    if delay is None:
                        raise
                    log.warning(
                        "file=%s link download attempt %d/%d failed, retrying in %.1fs: %s",
                        file_id,
                        attempt,
                        max_attempts,
                        delay,
                        e,
                    )
                    seen["phase"] = f"等待重试 ({attempt}/{DOWNLOAD_RETRIES})"
                    entry.phase = seen["phase"]
                    entry.speed = 0
                    board.notify()
                    await asyncio.sleep(delay)
                    if is_file_reference_expired(e):
                        try:
                            refreshed = await client.get_messages(cur_msg.chat_id, ids=cur_msg.id)
                            if refreshed and refreshed.file:
                                cur_msg = refreshed
                        except Exception as re_err:
                            log.warning("file=%s could not refresh message for retry: %s", file_id, re_err)
            watcher.cancel()
            job = await core("POST", f"/api/transfers/{file_id}/ready", {"local": str(target.relative_to(DOWNLOADS)), "deleteSource": True})
            log.info("file=%s ready kind=telegram-link size=%d", file_id, job.get("size", size))
        except (Exception, asyncio.CancelledError) as e:
            watcher.cancel()
            shutil.rmtree(target_dir, ignore_errors=True)
            if seen["canceled"]:
                log.info("file=%s canceled kind=telegram-link", file_id)
                entry.state = "canceled"
                board.notify()
                return
            log.exception("file=%s link download failed", file_id)
            try:
                await core("POST", f"/api/transfers/{file_id}/fail", {"error": str(e)})
            except Exception:
                pass
            entry.state = "failed"
            entry.error = f"{e}{low_disk_hint()}"
            board.notify()
            return
    entry.state = "queued"
    entry.phase = "排队上传"
    entry.done = None
    entry.speed = 0
    entry.size = job.get("size", size)
    entry.stage = target_dir
    entry.follow_core = True
    board.notify()


async def on_media(update: Update, context: ContextTypes.DEFAULT_TYPE) -> None:
    global leftover
    msg = update.effective_message
    if not allowed(update):
        return
    media = msg.document or msg.video or msg.audio or msg.voice or msg.animation or msg.video_note or (msg.photo[-1] if msg.photo else None)
    if media is None:
        return
    name = getattr(media, "file_name", None)
    if not name:
        ext = {"photo": ".jpg", "video": ".mp4", "voice": ".ogg", "audio": ".mp3", "video_note": ".mp4", "animation": ".mp4"}
        kind = next((k for k in ext if getattr(msg, k, None)), "photo")
        name = f"{kind}-{time.strftime('%Y%m%d-%H%M%S')}-{msg.message_id}{ext[kind]}"
    name = Path(name).name
    size = getattr(media, "file_size", None) or 0
    try:
        # Register in core FIRST (as queued) so a Telegram reply timeout can never drop a task.
        job = await core("POST", "/api/transfers", {"kind": "upload", "pending": True, "queued": True, "name": name, "remote": REMOTE_DIR, "size": size})
    except Exception as e:
        fallback_id = str(uuid.uuid4())
        register_sensitive(name, fallback_id)
        log.warning("file=%s failed to register media transfer: %s", fallback_id, e)
        board = get_chat_board(msg)
        entry = board.add(fallback_id, name, size=size, source=msg)
        entry.state = "failed"
        entry.error = str(e)
        board.ensure_running(context.application.create_task)
        board.notify()
        return
    file_id = job["id"]
    register_sensitive(name, file_id)
    log.info("file=%s received kind=media size=%d", file_id, size)
    board = get_chat_board(msg)
    entry = board.add(file_id, name, size=size, phase="排队中", source=msg)
    board.ensure_running(context.application.create_task)
    # Stage under an opaque UUID path so local errors and ffmpeg logs never leak the filename.
    target_dir = DOWNLOADS / "telegram" / file_id  # message ids repeat across chats
    target = target_dir / "file"
    seen = {"phase": "从 Telegram 下载", "have": False, "canceled": False, "done": 0}
    source, note = None, ""

    async with download_sem():
        try:
            cur = await core("POST", f"/api/transfers/{file_id}/progress", {"done": 0, "size": size})
            if cur["state"] == "canceled":
                log.info("file=%s canceled kind=media", file_id)
                entry.state = "canceled"
                board.notify()
                return
        except Exception as e:
            log.warning("file=%s progress not reported: %s", file_id, e)

        entry.state = "active"
        entry.phase = "从 Telegram 下载"
        entry.done = 0

        if not waiting:
            leftover = temp_bytes() or 0
            pace.update(at=0.0, bytes=0, speed=0)
        base_bytes = temp_bytes() or 0
        # The same file sent twice is fetched once.
        waiting[file_id] = (getattr(media, "file_unique_id", None) or file_id, size)
        active_task: asyncio.Task | None = None

        async def watch() -> None:
            nonlocal base_bytes
            while True:
                raw = temp_bytes()
                shared = not seen["have"] and len(dict(waiting.values())) > 1
                if seen["have"]:
                    done = size
                elif raw is None or shared:
                    done = None
                else:
                    if raw < base_bytes:
                        base_bytes = raw
                    done = min(raw - base_bytes, size or (raw - base_bytes))
                if done is not None:
                    seen["done"] = done
                try:
                    cur = await core("POST", f"/api/transfers/{file_id}/progress", {"done": seen["done"], "size": size})
                    if cur["state"] == "canceled":
                        seen["canceled"] = True
                        if active_task is not None and not active_task.done():
                            active_task.cancel()
                        return
                    entry.state = "active"
                    entry.phase = seen["phase"]
                    entry.size = size
                    if shared and raw is not None:
                        entry.shared_total = shared_fetch_snapshot(max(raw - leftover, 0))
                        entry.done = None
                        entry.speed = 0
                    else:
                        entry.shared_total = None
                        entry.done = done
                        entry.speed = cur.get("speed", 0)
                except Exception as e:
                    log.warning("file=%s progress not reported: %s", file_id, e)
                await asyncio.sleep(INTERVAL)

        watcher = context.application.create_task(watch())
        try:
            max_attempts = 1 + DOWNLOAD_RETRIES
            try:
                for attempt in range(1, max_attempts + 1):
                    if seen["canceled"]:
                        raise asyncio.CancelledError
                    seen["phase"] = "从 Telegram 下载"
                    entry.phase = seen["phase"]
                    try:
                        # A local Bot API server answers only after it has fetched the whole file.
                        # Use asyncio.create_task so handled errors are not double-logged by PTB's error handler.
                        active_task = asyncio.create_task(media.get_file(read_timeout=3600))
                        tg_file = await active_task
                        break
                    except Exception as e:
                        if seen["canceled"]:
                            raise
                        delay = download_retry_delay(e, attempt)
                        if delay is None:
                            raise
                        log.warning(
                            "file=%s media download attempt %d/%d failed, retrying in %.1fs: %s",
                            file_id,
                            attempt,
                            max_attempts,
                            delay,
                            e,
                        )
                        seen["phase"] = f"等待重试 ({attempt}/{DOWNLOAD_RETRIES})"
                        entry.phase = seen["phase"]
                        entry.speed = 0
                        board.notify()
                        active_task = asyncio.create_task(asyncio.sleep(delay))
                        await active_task
            finally:
                active_task = None
                waiting.pop(file_id, None)
            size, seen["have"], seen["phase"] = tg_file.file_size or size, True, "转存到上传目录"
            entry.size = size
            entry.phase = "转存到上传目录"
            entry.done = size
            entry.shared_total = None
            local = None
            fetched_to = Path(tg_file.file_path) if LOCAL_MODE and tg_file.file_path else None
            if fetched_to is not None:
                register_sensitive(fetched_to, file_id)
            earlier = moved.get(fetched_to)
            if fetched_to and not fetched_to.is_file() and earlier and earlier.is_file():
                # Another message with the same file took it first: share its copy.
                target_dir = API_DIR / "crypta" / file_id
                target = target_dir / "file"
                target_dir.mkdir(parents=True, exist_ok=True)
                os.link(earlier, target)
                local = f"{API_SHARE}/{target.relative_to(API_DIR)}"
            elif fetched_to and fetched_to.is_file():
                source = fetched_to
                if API_SHARE and source.is_relative_to(API_DIR):
                    target_dir = API_DIR / "crypta" / file_id
                    target = target_dir / "file"
                    target_dir.mkdir(parents=True, exist_ok=True)
                    try:
                        source.rename(target)  # same volume: no copy
                        moved[source] = target
                        source, local = None, f"{API_SHARE}/{target.relative_to(API_DIR)}"
                    except OSError as e:
                        log.warning("file=%s could not move local file, copying instead: %s", file_id, type(e).__name__)
                        shutil.rmtree(target_dir, ignore_errors=True)
                        target_dir = DOWNLOADS / "telegram" / file_id
                        target = target_dir / "file"
                if local is None:
                    target_dir.mkdir(parents=True, exist_ok=True)
                    await asyncio.to_thread(shutil.copyfile, source, target)
            else:
                target_dir.mkdir(parents=True, exist_ok=True)
                try:
                    for attempt in range(1, max_attempts + 1):
                        if seen["canceled"]:
                            raise asyncio.CancelledError
                        try:
                            active_task = asyncio.create_task(tg_file.download_to_drive(custom_path=target, read_timeout=600))
                            await active_task
                            break
                        except Exception as e:
                            if seen["canceled"]:
                                raise
                            delay = download_retry_delay(e, attempt)
                            if delay is None:
                                raise
                            log.warning(
                                "file=%s media download_to_drive attempt %d/%d failed, retrying in %.1fs: %s",
                                file_id,
                                attempt,
                                max_attempts,
                                delay,
                                e,
                            )
                            seen["phase"] = f"等待重试 ({attempt}/{DOWNLOAD_RETRIES})"
                            entry.phase = seen["phase"]
                            entry.speed = 0
                            board.notify()
                            active_task = asyncio.create_task(asyncio.sleep(delay))
                            await active_task
                            seen["phase"] = "转存到上传目录"
                            entry.phase = seen["phase"]
                            active_task = asyncio.create_task(media.get_file(read_timeout=3600))
                            tg_file = await active_task
                finally:
                    active_task = None
            watcher.cancel()
            job = await core("POST", f"/api/transfers/{file_id}/ready", {"local": local or str(target.relative_to(DOWNLOADS)), "deleteSource": True})
            log.info("file=%s ready kind=media size=%d", file_id, size)
        except (Exception, asyncio.CancelledError) as e:
            watcher.cancel()
            shutil.rmtree(target_dir, ignore_errors=True)
            if seen["canceled"]:
                log.info("file=%s canceled kind=media", file_id)
                entry.state = "canceled"
                board.notify()
                return
            log.exception("file=%s media failed", file_id)
            try:
                await core("POST", f"/api/transfers/{file_id}/fail", {"error": str(e)})
            except Exception:
                pass
            hint = "（官方 Bot API 只能下载 20 MB 以内的文件；更大的文件需要自建 Bot API 服务器，见 README）" if "too big" in str(e).lower() else low_disk_hint()
            entry.state = "failed"
            entry.error = f"{e}{hint}"
            board.notify()
            return
        finally:
            # The Bot API server keeps every file it fetched; ours is copied or moved by now.
            if source is not None:
                try:
                    source.unlink()
                except OSError as e:
                    log.warning("file=%s could not delete local Bot API file: %s", file_id, type(e).__name__)
                    note = "\n⚠️ Bot API 服务器上的原始文件没能删除（它的数据目录对机器人是只读的），请把挂载改成可写。"
    entry.state = "queued"
    entry.phase = "排队上传"
    entry.done = None
    entry.speed = 0
    entry.shared_total = None
    entry.note = note
    entry.stage = target_dir
    entry.follow_core = True
    board.notify()


async def on_text(update: Update, context: ContextTypes.DEFAULT_TYPE) -> None:
    msg = update.effective_message
    if not allowed(update):
        return
    uid = update.effective_user.id
    if uid in logins and update.effective_chat.type == "private":
        await login_step(msg, uid)
        return
    text = msg.text or ""
    urls = URL_RE.findall(text)
    if not urls:
        await msg.reply_text("没有找到链接。发文件、http(s) 链接、百度网盘分享链接（带提取码）、磁力链接或 ed2k 链接给我。")
        return
    for url in urls:
        url = with_share_code(url, text)
        if link := LINK_RE.match(url):
            await on_link(msg, context, uid, link)
            continue
        fallback_id = str(uuid.uuid4())
        register_sensitive(url, fallback_id)
        try:
            job = await core("POST", "/api/transfers", {"kind": "url", "url": url, "remote": REMOTE_DIR})
        except Exception as e:
            log.warning("file=%s failed to queue url transfer: %s", fallback_id, e)
            board = get_chat_board(msg)
            entry = board.add(fallback_id, url, source=msg)
            entry.state = "failed"
            entry.error = str(e)
            board.ensure_running(context.application.create_task)
            board.notify()
            continue
        file_id = job["id"]
        register_sensitive(url, file_id)
        log.info("file=%s queued kind=url", file_id)
        board = get_chat_board(msg)
        entry = board.add(file_id, job.get("name") or url, phase="排队下载", source=msg)
        entry.follow_core = True
        board.ensure_running(context.application.create_task)
        board.notify()


async def on_error(update: object, context: ContextTypes.DEFAULT_TYPE) -> None:
    log.error("unhandled bot error", exc_info=context.error)


def main() -> None:
    configure_logging()
    log.info(
        "bot starting local_mode=%s download_concurrent=%d link_concurrent=%d download_retries=%d",
        LOCAL_MODE,
        DOWNLOAD_CONCURRENT,
        LINK_CONCURRENT,
        DOWNLOAD_RETRIES,
    )
    builder = (
        Application.builder()
        .token(TOKEN)
        .concurrent_updates(True)
        .connection_pool_size(256)
        .pool_timeout(30.0)
        .connect_timeout(15.0)
        .read_timeout(30.0)
        .write_timeout(30.0)
    )
    # A self-hosted Bot API server lifts the 20 MB download limit.
    if base := os.environ.get("TELEGRAM_API_BASE"):
        base = base.rstrip("/")
        builder = builder.base_url(f"{base}/bot").base_file_url(f"{base}/file/bot").local_mode(LOCAL_MODE)
    app = builder.build()
    app.add_error_handler(on_error)
    if not ALLOWED:
        log.warning("TELEGRAM_ALLOWED_USERS is empty: the bot will only answer /start with the sender's user id")
    app.add_handler(CommandHandler("start", start))
    app.add_handler(CommandHandler("login", login))
    app.add_handler(CommandHandler("logout", logout))
    app.add_handler(CommandHandler("cancel", cancel))
    app.add_handler(MessageHandler(filters.ATTACHMENT, on_media))
    app.add_handler(MessageHandler(filters.TEXT & ~filters.COMMAND, on_text))
    app.run_polling(allowed_updates=["message"])


if __name__ == "__main__":
    main()
