import asyncio
import importlib.util
import io
import logging
import sys
import types
import unittest
import uuid
from pathlib import Path


def load_bot_module():
    """Import plugins/telegram/bot.py with lightweight stubs for optional runtime deps."""
    stubs = {}

    def ensure_stub(name: str, attrs: dict):
        if name not in sys.modules:
            mod = types.ModuleType(name)
            for k, v in attrs.items():
                setattr(mod, k, v)
            sys.modules[name] = mod
            stubs[name] = mod

    class RetryAfter(Exception):
        def __init__(self, retry_after=0.01):
            super().__init__(f"Flood control exceeded. Retry in {retry_after} seconds")
            self.retry_after = retry_after

    class NetworkError(Exception):
        pass

    class TimedOut(NetworkError):
        pass

    class BadRequest(Exception):
        pass

    class FloodWaitError(Exception):
        def __init__(self, seconds=0.01):
            super().__init__(f"A wait of {seconds} seconds is required")
            self.seconds = seconds

    class FileReferenceExpiredError(Exception):
        pass

    ensure_stub("httpx", {"AsyncClient": object})
    ensure_stub("telegram", {"Message": object, "Update": object})
    ensure_stub(
        "telegram.error",
        {"BadRequest": BadRequest, "NetworkError": NetworkError, "RetryAfter": RetryAfter, "TimedOut": TimedOut},
    )
    ensure_stub(
        "telegram.ext",
        {
            "Application": object,
            "CommandHandler": object,
            "ContextTypes": types.SimpleNamespace(DEFAULT_TYPE=object),
            "MessageHandler": object,
            "filters": types.SimpleNamespace(ATTACHMENT=None, TEXT=0, COMMAND=0),
        },
    )
    ensure_stub(
        "telethon",
        {
            "TelegramClient": object,
            "errors": types.SimpleNamespace(
                FloodWaitError=FloodWaitError,
                FileReferenceExpiredError=FileReferenceExpiredError,
            ),
        },
    )
    ensure_stub("telethon.tl", {})
    ensure_stub("telethon.tl.functions", {})
    ensure_stub("telethon.tl.functions.messages", {"GetDiscussionMessageRequest": object})

    bot_path = Path(__file__).with_name("bot.py")
    spec = importlib.util.spec_from_file_location("crypta_bot_under_test", bot_path)
    mod = importlib.util.module_from_spec(spec)
    assert spec and spec.loader
    spec.loader.exec_module(mod)
    return mod


class TestBotLogRedaction(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.bot = load_bot_module()

    def setUp(self):
        self.bot._SENSITIVE.clear()
        self.bot.TOKEN = "123456789:AAFakeSecretBotTokenValue1234567890"
        self.bot.ACCOUNT_API_HASH = "abcdef1234567890abcdef1234567890"

    def test_redacts_filenames_urls_paths_and_tokens(self):
        fid = str(uuid.uuid4())
        secret_name = "绝密视频 [4K].mkv"
        secret_url = "https://files.example.com/private/Ultra%20Secret%20Film.mp4?sig=999"
        bot_api_file = f"/var/lib/telegram-bot-api/{self.bot.TOKEN}/documents/{secret_name}"

        self.bot.register_sensitive(secret_name, fid)
        self.bot.register_sensitive(secret_url, fid)
        self.bot.register_sensitive(bot_api_file, fid)

        stream = io.StringIO()
        handler = logging.StreamHandler(stream)
        handler.setFormatter(self.bot.RedactingFormatter("%(name)s %(message)s"))
        logger = logging.getLogger("test-redaction")
        logger.handlers.clear()
        logger.setLevel(logging.INFO)
        logger.propagate = False
        logger.addHandler(handler)

        logger.info("file=%s received kind=media size=1024", fid)
        try:
            raise OSError(
                f"failed on {bot_api_file} and {secret_url} (Ultra Secret Film.mp4) with {self.bot.ACCOUNT_API_HASH}"
            )
        except OSError:
            logger.exception("file=%s media failed", fid)

        out = stream.getvalue()
        self.assertIn(f"file={fid}", out)
        for forbidden in (
            "绝密视频",
            "[4K]",
            ".mkv",
            "Ultra Secret Film",
            "Ultra%20Secret",
            ".mp4",
            "files.example.com",
            "sig=999",
            self.bot.TOKEN,
            self.bot.ACCOUNT_API_HASH,
            "/var/lib/telegram-bot-api/",
        ):
            self.assertNotIn(forbidden, out, f"leaked {forbidden!r} in:\n{out}")

    def test_finds_baidu_links_and_their_code(self):
        text = "通过网盘分享的文件：a.mkv\n链接: https://pan.baidu.com/s/1AbC_d-9 提取码: x1Y2\nmagnet:?xt=urn:btih:abc&dn=a.mkv ed2k://|file|a.mkv|12|ABCDEF|/ baidu:https://example.com/a.zip"
        urls = [self.bot.with_share_code(u, text) for u in self.bot.URL_RE.findall(text)]
        self.assertEqual(urls, [
            "https://pan.baidu.com/s/1AbC_d-9?pwd=x1Y2",
            "magnet:?xt=urn:btih:abc&dn=a.mkv",
            "ed2k://|file|a.mkv|12|ABCDEF|/",
            "baidu:https://example.com/a.zip",
        ])
        self.assertEqual(self.bot.with_share_code("https://pan.baidu.com/s/1AbC?pwd=abcd", "提取码: zzzz"), "https://pan.baidu.com/s/1AbC?pwd=abcd")
        self.assertEqual(self.bot.with_share_code("https://example.com/a", "提取码: zzzz"), "https://example.com/a")
        out = self.bot.sanitize_log_text("failed magnet:?xt=urn:btih:abc&dn=secret.mkv")
        self.assertNotIn("secret", out)

    def test_preserves_uuid_staging_path_redacts_named_download_path(self):
        fid = str(uuid.uuid4())
        text = (
            f"ok=/downloads/telegram/{fid}/file "
            f"bad=/downloads/telegram/123/secret_file.zip "
            f"win=C:\\Users\\Alice\\secret.mp4"
        )
        out = self.bot.sanitize_log_text(text)
        self.assertIn(f"/downloads/telegram/{fid}/file", out)
        self.assertNotIn("secret_file.zip", out)
        self.assertNotIn("secret.mp4", out)
        self.assertIn("<download-path>", out)
        self.assertIn("<path>", out)


class TestBotConcurrencyAndStatus(unittest.IsolatedAsyncioTestCase):
    @classmethod
    def setUpClass(cls):
        cls.bot = load_bot_module()

    def setUp(self):
        self.bot._chat_pacers.clear()
        self.bot.SEND_GAP = 0.0
        self.bot.EDIT_GAP = 0.0

    async def test_status_survives_initial_timeout_and_delivers_final(self):
        sent = []
        calls = {"n": 0}
        TimedOut = self.bot.TimedOut

        class FakeSent:
            def __init__(self, text):
                self.text = text
                self.edits = []

            async def edit_text(self, text, **kwargs):
                self.text = text
                self.edits.append(text)

        class FakeIncoming:
            chat_id = 1001

            async def reply_text(self, text, **kwargs):
                calls["n"] += 1
                if calls["n"] <= 2:
                    raise TimedOut("Timed out")
                m = FakeSent(text)
                sent.append(m)
                return m

        status = self.bot.Status(FakeIncoming(), file_id=str(uuid.uuid4()))
        await status.send_initial("排队中：video.mp4")
        # Initial reply timed out cleanly without raising.
        self.assertIsNone(status.message)
        # Final status still delivers by sending a fresh reply.
        await status.show("✅ 已加密保存：/Telegram/video.mp4", final=True)
        self.assertEqual(len(sent), 1)
        self.assertIn("已加密保存", sent[0].text)

    async def test_status_ignores_not_modified_and_shares_retry_after(self):
        BadRequest = self.bot.BadRequest
        RetryAfter = self.bot.RetryAfter
        edits = []

        class FakeSent:
            def __init__(self, text):
                self.text = text
                self.first_edit = True

            async def edit_text(self, text, **kwargs):
                if self.first_edit:
                    self.first_edit = False
                    raise BadRequest("Message is not modified")
                edits.append(text)
                self.text = text

        class FakeIncoming:
            chat_id = 2002

            def __init__(self):
                self.raised = False

            async def reply_text(self, text, **kwargs):
                if not self.raised:
                    self.raised = True
                    raise RetryAfter(0.01)
                return FakeSent(text)

        status = self.bot.Status(FakeIncoming(), file_id=str(uuid.uuid4()))
        await status.send_initial("排队中：a.mp4")
        self.assertIsNotNone(status.message)
        # First edit hits BadRequest("not modified") and updates self.text silently.
        await status.show("从 Telegram 下载：a.mp4", final=False)
        self.assertEqual(status.text, "从 Telegram 下载：a.mp4")
        await status.show("✅ 完成", final=True)
        self.assertEqual(edits, ["✅ 完成"])

    async def test_status_falls_back_to_plain_text_when_markup_is_rejected(self):
        BadRequest = self.bot.BadRequest
        calls = []

        class FakeSent:
            async def edit_text(self, text, **kwargs):
                calls.append(("edit", text, kwargs.get("parse_mode")))
                if kwargs.get("parse_mode"):
                    raise BadRequest("Can't parse entities: unsupported start tag")

        class FakeIncoming:
            chat_id = 7007

            async def reply_text(self, text, **kwargs):
                calls.append(("reply", text, kwargs.get("parse_mode")))
                if kwargs.get("parse_mode"):
                    raise BadRequest("Can't parse entities: unsupported start tag")
                return FakeSent()

        status = self.bot.Status(FakeIncoming())
        await status.send_initial("⏳ <b>排队中</b>\n📄 a&amp;b.mp4")
        self.assertEqual(calls[-1], ("reply", "⏳ 排队中\n📄 a&b.mp4", None))
        await status.show("✅ <b>完成</b>", final=True)
        self.assertEqual(calls[-1], ("edit", "✅ 完成", None))

    async def test_group_chats_get_slower_progress_edits(self):
        def make(chat):
            edits = []

            class FakeSent:
                async def edit_text(self, text, **kwargs):
                    edits.append(text)

            class FakeIncoming:
                chat_id = chat

                async def reply_text(self, text, **kwargs):
                    return FakeSent()

            return self.bot.Status(FakeIncoming()), edits

        for chat, expected in ((8008, ["a", "b", "done"]), (-1001234567890, ["a", "done"])):
            status, edits = make(chat)
            await status.send_initial("start")
            await status.show("a")
            await status.show("b")  # right after "a": skipped in a group
            await status.show("done", final=True)  # the final message is never held back
            self.assertEqual(edits, expected, chat)

    def test_default_download_concurrency_is_one(self):
        self.assertEqual(self.bot.DOWNLOAD_CONCURRENT, 1)

    def test_detect_local_mode_auto_enables_for_mounted_bot_api(self):
        existing = Path(__file__).parent
        missing = Path(__file__).parent / "__definitely_missing_dir__"
        self.assertTrue(self.bot.detect_local_mode("1", "", missing))
        self.assertFalse(self.bot.detect_local_mode("0", "http://telegram-bot-api:8081", existing))
        self.assertTrue(self.bot.detect_local_mode("", "http://telegram-bot-api:8081", existing))
        self.assertFalse(self.bot.detect_local_mode("", "", existing))
        self.assertFalse(self.bot.detect_local_mode("", "http://telegram-bot-api:8081", missing))

    async def test_chat_board_merges_batch_into_single_live_message(self):
        self.bot._active_boards.clear()
        orig_coalesce = self.bot.BOARD_COALESCE
        orig_interval = self.bot.INTERVAL
        orig_core = self.bot.core
        self.bot.BOARD_COALESCE = 0.02
        self.bot.INTERVAL = 0.05

        sent_messages = []

        class FakeSent:
            def __init__(self, text):
                self.text = text
                self.edits = []

            async def edit_text(self, text, **kwargs):
                self.text = text
                self.edits.append(text)

        class FakeIncoming:
            chat_id = 3003

            async def reply_text(self, text, **kwargs):
                m = FakeSent(text)
                sent_messages.append(m)
                return m

        core_state = {
            "f2": {"id": "f2", "name": "video_02.mp4", "state": "running", "phase": "uploading", "done": 500_000_000, "size": 1_000_000_000, "speed": 40_000_000},
        }
        core_calls = {"n": 0}

        async def fake_core(method, path, body=None):
            core_calls["n"] += 1
            return {"transfers": list(core_state.values())}

        self.bot.core = fake_core
        try:
            msg = FakeIncoming()
            board = self.bot.get_chat_board(msg)
            # Simulate 20 files arriving in a burst.
            entries = [board.add(f"f{i}", f"video_{i:02d}.mp4", size=1_000_000_000) for i in range(1, 21)]
            entries[0].state = "active"
            entries[0].phase = "从 Telegram 下载"
            entries[0].done = 400_000_000
            entries[0].speed = 20_000_000
            entries[1].state = "queued"
            entries[1].follow_core = True

            runner = asyncio.create_task(board.run())
            await asyncio.sleep(0.08)

            # All 20 files must be consolidated into ONE single message (not 20).
            self.assertEqual(len(sent_messages), 1)
            combined = sent_messages[0].text
            self.assertIn("已完成 0/20", combined)
            self.assertIn("video_01.mp4", combined)
            self.assertIn("video_02.mp4", combined)
            self.assertIn("加密上传", combined)
            self.assertIn("排队 18", combined)

            # Finish all 20 entries (19 done, 1 failed) and confirm final edit + seal.
            core_state["f2"] = {"id": "f2", "name": "video_02.mp4", "state": "done", "remote": "Telegram/video_02.mp4"}
            for i, e in enumerate(entries):
                if i == 1:
                    continue  # completed via core poll
                if i == 19:
                    e.state = "failed"
                    e.error = "disk full"
                else:
                    e.state = "done"
                    e.remote = f"Telegram/video_{i + 1:02d}.mp4"
            board.notify()
            await asyncio.wait_for(runner, timeout=2.0)

            self.assertTrue(board.sealed)
            self.assertNotIn(3003, self.bot._active_boards)
            self.assertEqual(len(sent_messages), 1)
            final_text = sent_messages[0].text
            self.assertIn("完成 19", final_text)
            self.assertIn("失败 1", final_text)
            self.assertIn("disk full", final_text)
            self.assertLessEqual(len(final_text), 4000)

            # A subsequent batch creates a fresh ChatBoard instead of reusing the sealed one.
            next_board = self.bot.get_chat_board(msg)
            self.assertIsNot(next_board, board)
        finally:
            self.bot.BOARD_COALESCE = orig_coalesce
            self.bot.INTERVAL = orig_interval
            self.bot.core = orig_core

    def test_chat_board_render_stays_under_telegram_limit_for_many_files(self):
        class FakeIncoming:
            chat_id = 4004

        board = self.bot.ChatBoard(4004, FakeIncoming())
        for i in range(60):
            e = board.add(f"id-{i}", f"very_long_movie_filename_number_{i:03d}_1080p_x264.mp4", size=1_500_000_000)
            e.state = "done"
            e.remote = f"Telegram/very_long_movie_filename_number_{i:03d}_1080p_x264.mp4"
        rendered = board.render()
        self.assertLessEqual(len(rendered), 4000)
        self.assertIn("全部完成</b> · 共 60 个文件", rendered)
        self.assertIn("另有", rendered)
        self.assertEqual(rendered.count("<blockquote expandable>"), rendered.count("</blockquote>"))

    def test_progress_bar_has_eighth_cell_resolution(self):
        bar = self.bot.bar
        self.assertEqual(bar(0, 4), "<code>▕░░░░▏</code>")
        self.assertEqual(bar(1, 4), "<code>▕████▏</code>")
        self.assertEqual(bar(0.5, 4), "<code>▕██░░▏</code>")
        self.assertEqual(bar(0.42, 20), "<code>▕████████▍░░░░░░░░░░░▏</code>")
        for f in (0, 0.01, 0.333, 0.5, 0.999, 1, 1.5, -1):
            self.assertEqual(len(bar(f, 16)), len("<code></code>") + 18)

    def test_progress_and_board_escape_file_names(self):
        text = self.bot.progress("从 Telegram 下载", "<b>a&b</b>.mkv", 100, 400, 10)
        self.assertIn("&lt;b&gt;a&amp;b&lt;/b&gt;.mkv", text)
        self.assertIn("第 1/2 步", text)
        self.assertIn("25%", text)
        self.assertIn("剩余", text)

        class FakeIncoming:
            chat_id = 5005

        board = self.bot.ChatBoard(5005, FakeIncoming())
        a = board.add("a", "<x>.mp4", size=1000)
        a.state, a.phase, a.done, a.speed = "active", "加密上传", 500, 50
        b = board.add("b", "y&z.mp4", size=1000)
        b.state, b.error = "failed", "<boom>"
        rendered = board.render()
        self.assertIn("&lt;x&gt;.mp4", rendered)
        self.assertIn("y&amp;z.mp4", rendered)
        self.assertIn("&lt;boom&gt;", rendered)
        self.assertIn("75%", rendered)  # half of step 2 of 2
        plain = self.bot.html_to_plain(rendered)
        self.assertIn("<x>.mp4", plain)

    def test_done_message_reports_size_and_time(self):
        class FakeIncoming:
            chat_id = 6006

        board = self.bot.ChatBoard(6006, FakeIncoming())
        e = board.add("a", "movie.mkv", size=3 * 1024**3)
        e.created_at -= 252
        e.state, e.remote = "done", "Telegram/movie.mkv"
        rendered = board.render()
        self.assertIn("已加密保存", rendered)
        self.assertIn("<code>/Telegram/movie.mkv</code>", rendered)
        self.assertIn("3.0 GB · 用时 4分12秒 · 平均", rendered)

    def test_baidu_job_is_followed_into_its_uploads(self):
        class FakeIncoming:
            chat_id = 7007

        jobs = [{"id": "p", "kind": "baidu", "state": "running", "phase": "offline", "name": "磁力链接"}]

        async def fake_core(method, path, body=None):
            return {"transfers": jobs}

        real, self.bot.core = self.bot.core, fake_core
        self.addCleanup(setattr, self.bot, "core", real)
        board = self.bot.ChatBoard(7007, FakeIncoming())
        board.add("p", "磁力链接").follow_core = True
        asyncio.run(board._poll_core())
        self.assertEqual(board.entries[0].phase, "百度网盘离线下载")
        jobs[0]["state"] = "done"
        jobs += [
            {"id": "k1", "kind": "upload", "parent": "p", "state": "running", "phase": "uploading", "name": "e1.mkv", "size": 10, "done": 5},
            {"id": "k2", "kind": "upload", "parent": "p", "state": "queued", "name": "e2.mkv", "size": 20},
        ]
        asyncio.run(board._poll_core())
        self.assertEqual([(e.key, e.name, e.is_terminal) for e in board.entries], [("k1", "e1.mkv", False), ("k2", "e2.mkv", False)])
        for j in jobs:
            j["state"], j["remote"] = "done", "Telegram/" + j["name"]
        asyncio.run(board._poll_core())
        self.assertTrue(board.all_terminal())
        self.assertEqual(board.entries[1].remote, "Telegram/e2.mkv")


class TestBotDownloadRetries(unittest.IsolatedAsyncioTestCase):
    @classmethod
    def setUpClass(cls):
        cls.bot = load_bot_module()

    def setUp(self):
        self.bot._chat_pacers.clear()
        self.bot._active_boards.clear()
        self.bot.waiting.clear()
        self.bot.moved.clear()
        self.bot._download_sem = None
        self.bot._link_sem = None
        self.orig = {
            "core": self.bot.core,
            "ALLOWED": self.bot.ALLOWED,
            "DOWNLOADS": self.bot.DOWNLOADS,
            "API_DIR": self.bot.API_DIR,
            "API_SHARE": self.bot.API_SHARE,
            "LOCAL_MODE": self.bot.LOCAL_MODE,
            "INTERVAL": self.bot.INTERVAL,
            "BOARD_COALESCE": self.bot.BOARD_COALESCE,
            "DOWNLOAD_RETRIES": self.bot.DOWNLOAD_RETRIES,
            "DOWNLOAD_RETRY_DELAY": self.bot.DOWNLOAD_RETRY_DELAY,
            "SEND_GAP": self.bot.SEND_GAP,
            "EDIT_GAP": self.bot.EDIT_GAP,
        }
        self.bot.ALLOWED = {1}
        self.bot.INTERVAL = 0.02
        self.bot.BOARD_COALESCE = 0.01
        self.bot.DOWNLOAD_RETRIES = 3
        self.bot.DOWNLOAD_RETRY_DELAY = 0.01
        self.bot.SEND_GAP = 0.0
        self.bot.EDIT_GAP = 0.0

    def tearDown(self):
        for k, v in self.orig.items():
            setattr(self.bot, k, v)
        self.bot._active_boards.clear()
        self.bot.waiting.clear()
        self.bot.moved.clear()
        self.bot._download_sem = None
        self.bot._link_sem = None

    def test_download_retry_delay_classification(self):
        BadRequest = self.bot.BadRequest
        TimedOut = self.bot.TimedOut
        NetworkError = self.bot.NetworkError
        RetryAfter = self.bot.RetryAfter
        self.bot.DOWNLOAD_RETRIES = 3
        self.bot.DOWNLOAD_RETRY_DELAY = 5.0

        # Exponential backoff on transient Bot API / network errors.
        self.assertEqual(
            self.bot.download_retry_delay(BadRequest("Wrong file_id or the file is temporarily unavailable"), 1),
            5.0,
        )
        self.assertEqual(
            self.bot.download_retry_delay(BadRequest("Wrong file_id or the file is temporarily unavailable"), 2),
            10.0,
        )
        self.assertEqual(self.bot.download_retry_delay(TimedOut("timed out"), 3), 20.0)
        self.assertIsNone(self.bot.download_retry_delay(TimedOut("timed out"), 4))
        self.assertEqual(self.bot.download_retry_delay(NetworkError("connection reset"), 1), 5.0)
        self.assertEqual(self.bot.download_retry_delay(RetryAfter(12), 1), 13.0)

        # Telethon transient errors.
        self.assertEqual(self.bot.download_retry_delay(self.bot.errors.FloodWaitError(9), 1), 10.0)
        self.assertEqual(self.bot.download_retry_delay(self.bot.errors.FileReferenceExpiredError(), 1), 5.0)

        # Non-retryable errors fail fast.
        self.assertIsNone(self.bot.download_retry_delay(BadRequest("File is too big"), 1))
        self.assertIsNone(self.bot.download_retry_delay(BadRequest("Chat not found"), 1))
        self.assertIsNone(self.bot.download_retry_delay(OSError("No space left on device"), 1))
        self.assertIsNone(self.bot.download_retry_delay(asyncio.CancelledError(), 1))

    async def test_on_media_retries_temporarily_unavailable_and_succeeds(self):
        import tempfile

        BadRequest = self.bot.BadRequest
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            api_dir = tmp_path / "bot-api"
            dl_dir = tmp_path / "downloads"
            api_dir.mkdir()
            dl_dir.mkdir()
            fetched_file = api_dir / "videos" / "clip.mp4"
            fetched_file.parent.mkdir(parents=True)
            fetched_file.write_bytes(b"video-data")

            self.bot.API_DIR = api_dir
            self.bot.API_SHARE = "telegram-bot-api"
            self.bot.DOWNLOADS = dl_dir
            self.bot.LOCAL_MODE = True

            ready_calls = []
            fail_calls = []

            async def fake_core(method, path, body=None):
                if method == "POST" and path == "/api/transfers":
                    return {"id": "job-retry-1", "state": "queued"}
                if method == "POST" and path.endswith("/progress"):
                    return {"id": "job-retry-1", "state": "running", "speed": 100}
                if method == "POST" and path.endswith("/ready"):
                    ready_calls.append(body)
                    return {"id": "job-retry-1", "state": "queued", "size": 10}
                if method == "POST" and path.endswith("/fail"):
                    fail_calls.append(body)
                    return {"ok": True}
                if method == "GET" and path == "/api/transfers":
                    return {"transfers": [{"id": "job-retry-1", "name": "clip.mp4", "state": "done", "remote": "Telegram/clip.mp4"}]}
                raise AssertionError(f"unexpected core call {method} {path}")

            self.bot.core = fake_core

            attempts = {"n": 0}
            app_tasks_created = []

            class FakeMedia:
                file_name = "clip.mp4"
                file_size = 10
                file_unique_id = "uniq-1"

                async def get_file(self, read_timeout=3600):
                    attempts["n"] += 1
                    if attempts["n"] <= 2:
                        raise BadRequest("Wrong file_id or the file is temporarily unavailable")
                    return types.SimpleNamespace(file_size=10, file_path=str(fetched_file))

            class FakeSent:
                text = ""

                async def edit_text(self, text, **kwargs):
                    self.text = text

            class FakeMsg:
                chat_id = 9101
                message_id = 42
                document = None
                video = FakeMedia()
                audio = None
                voice = None
                animation = None
                video_note = None
                photo = None

                async def reply_text(self, text, **kwargs):
                    m = FakeSent()
                    m.text = text
                    return m

            def track_create_task(coro):
                app_tasks_created.append(getattr(coro, "__qualname__", str(coro)))
                return asyncio.create_task(coro)

            update = types.SimpleNamespace(effective_user=types.SimpleNamespace(id=1), effective_message=FakeMsg())
            context = types.SimpleNamespace(application=types.SimpleNamespace(create_task=track_create_task))

            await self.bot.on_media(update, context)
            board = self.bot._active_boards.get(9101)
            if board and board._task:
                await asyncio.wait_for(board._task, timeout=2.0)

            self.assertEqual(attempts["n"], 3)
            self.assertEqual(len(ready_calls), 1)
            self.assertEqual(fail_calls, [])
            # media.get_file must NOT be wrapped in context.application.create_task (avoids duplicate unhandled bot error).
            self.assertFalse(any("get_file" in name for name in app_tasks_created), app_tasks_created)

    async def test_on_media_aborts_retry_sleep_when_canceled(self):
        BadRequest = self.bot.BadRequest
        self.bot.DOWNLOAD_RETRIES = 3
        self.bot.DOWNLOAD_RETRY_DELAY = 10.0  # long sleep that must be canceled promptly
        self.bot.LOCAL_MODE = True

        progress_calls = {"n": 0}
        fail_calls = []

        async def fake_core(method, path, body=None):
            if method == "POST" and path == "/api/transfers":
                return {"id": "job-cancel-1", "state": "queued"}
            if method == "POST" and path.endswith("/progress"):
                progress_calls["n"] += 1
                state = "canceled" if progress_calls["n"] >= 3 else "running"
                return {"id": "job-cancel-1", "state": state, "speed": 0}
            if method == "POST" and path.endswith("/fail"):
                fail_calls.append(body)
                return {"ok": True}
            if method == "GET" and path == "/api/transfers":
                return {"transfers": []}
            raise AssertionError(f"unexpected core call {method} {path}")

        self.bot.core = fake_core
        attempts = {"n": 0}

        class FakeMedia:
            file_name = "slow.mp4"
            file_size = 100
            file_unique_id = "uniq-cancel"

            async def get_file(self, read_timeout=3600):
                attempts["n"] += 1
                raise BadRequest("Wrong file_id or the file is temporarily unavailable")

        class FakeSent:
            text = ""

            async def edit_text(self, text, **kwargs):
                self.text = text

        class FakeMsg:
            chat_id = 9102
            message_id = 43
            document = None
            video = FakeMedia()
            audio = None
            voice = None
            animation = None
            video_note = None
            photo = None

            async def reply_text(self, text, **kwargs):
                return FakeSent()

        update = types.SimpleNamespace(effective_user=types.SimpleNamespace(id=1), effective_message=FakeMsg())
        context = types.SimpleNamespace(application=types.SimpleNamespace(create_task=asyncio.create_task))

        await asyncio.wait_for(self.bot.on_media(update, context), timeout=1.0)
        board = self.bot._active_boards.get(9102)
        if board and board._task:
            await asyncio.wait_for(board._task, timeout=1.0)

        self.assertEqual(attempts["n"], 1)
        self.assertEqual(fail_calls, [])

    async def test_fetch_retries_and_refreshes_expired_file_reference(self):
        import tempfile

        with tempfile.TemporaryDirectory() as tmp:
            dl_dir = Path(tmp) / "downloads"
            dl_dir.mkdir()
            self.bot.DOWNLOADS = dl_dir

            ready_calls = []

            async def fake_core(method, path, body=None):
                if method == "POST" and path == "/api/transfers":
                    return {"id": "job-link-1", "state": "queued"}
                if method == "POST" and path.endswith("/progress"):
                    return {"id": "job-link-1", "state": "running", "speed": 100}
                if method == "POST" and path.endswith("/ready"):
                    ready_calls.append(body)
                    return {"id": "job-link-1", "state": "queued", "size": 5}
                if method == "GET" and path == "/api/transfers":
                    return {"transfers": [{"id": "job-link-1", "name": "link.mp4", "state": "done", "remote": "Telegram/link.mp4"}]}
                raise AssertionError(f"unexpected core call {method} {path}")

            self.bot.core = fake_core

            orig_msg = types.SimpleNamespace(
                chat_id=-1001,
                id=77,
                file=types.SimpleNamespace(name="link.mp4", size=5, ext=".mp4"),
                version=1,
            )
            fresh_msg = types.SimpleNamespace(
                chat_id=-1001,
                id=77,
                file=types.SimpleNamespace(name="link.mp4", size=5, ext=".mp4"),
                version=2,
            )
            seen_versions = []

            FileReferenceExpiredError = self.bot.errors.FileReferenceExpiredError

            class FakeClient:
                async def download_media(self, message, file, progress_callback=None):
                    seen_versions.append(message.version)
                    if message.version == 1:
                        raise FileReferenceExpiredError("file reference expired")
                    file.write(b"hello")
                    if progress_callback:
                        progress_callback(5, 5)
                    return file

                async def get_messages(self, chat_id, ids):
                    self.assert_args = (chat_id, ids)
                    return fresh_msg

            class FakeSent:
                text = ""

                async def edit_text(self, text, **kwargs):
                    self.text = text

            class FakeReplyMsg:
                chat_id = 9103

                async def reply_text(self, text, **kwargs):
                    return FakeSent()

            client = FakeClient()
            context = types.SimpleNamespace(application=types.SimpleNamespace(create_task=asyncio.create_task))
            await self.bot.fetch(client, orig_msg, FakeReplyMsg(), context)
            board = self.bot._active_boards.get(9103)
            if board and board._task:
                await asyncio.wait_for(board._task, timeout=2.0)

            self.assertEqual(seen_versions, [1, 2])
            self.assertEqual(client.assert_args, (-1001, 77))
            self.assertEqual(len(ready_calls), 1)


class FakeChat:
    """A chat whose messages have increasing ids and can be deleted."""

    def __init__(self, chat_id, deletable=True, bad_request=Exception):
        self.chat_id = chat_id
        self.next_id = 1
        self.messages = []
        self.deleted = []
        self.deletable = deletable
        self.bad_request = bad_request

    def message(self, text="", from_bot=False):
        chat = self

        class FakeMessage:
            def __init__(self):
                self.chat_id = chat.chat_id
                self.message_id = chat.next_id
                self.text = text
                self.from_bot = from_bot
                chat.next_id += 1
                chat.messages.append(self)

            async def reply_text(self, text, **kwargs):
                return chat.message(text, from_bot=True)

            async def edit_text(self, text, **kwargs):
                self.text = text

            async def delete(self):
                if not chat.deletable and not self.from_bot:
                    raise chat.bad_request("Message can't be deleted")
                chat.deleted.append(self.message_id)

        return FakeMessage()

    def live_bot_messages(self):
        return [m for m in self.messages if m.from_bot and m.message_id not in self.deleted]


class TestBoardRepostAndSourceCleanup(unittest.IsolatedAsyncioTestCase):
    @classmethod
    def setUpClass(cls):
        cls.bot = load_bot_module()

    def setUp(self):
        self.bot._chat_pacers.clear()
        self.bot._active_boards.clear()
        self.saved = {k: getattr(self.bot, k) for k in ("SEND_GAP", "EDIT_GAP", "BOARD_COALESCE", "INTERVAL", "REPOST_GAP", "DELETE_SOURCE")}
        self.bot.SEND_GAP = self.bot.EDIT_GAP = self.bot.BOARD_COALESCE = self.bot.REPOST_GAP = 0.0
        self.bot.INTERVAL = 0.02
        self.bot.DELETE_SOURCE = True

    def tearDown(self):
        for k, v in self.saved.items():
            setattr(self.bot, k, v)

    async def test_board_moves_below_new_files_and_deletes_saved_sources(self):
        chat = FakeChat(9009)
        first = chat.message("a.mp4")
        board = self.bot.get_chat_board(first)
        a = board.add("a", "a.mp4", size=100, source=first)
        a.state, a.done = "active", 10
        runner = asyncio.create_task(board.run())
        await asyncio.sleep(0.06)
        self.assertEqual([m.message_id for m in chat.live_bot_messages()], [2])

        second = chat.message("b.mp4")  # the user sends another file below the board
        self.assertIs(self.bot.get_chat_board(second), board)
        b = board.add("b", "b.mp4", size=100, source=second)
        b.state, b.done = "active", 50
        await asyncio.sleep(0.1)
        live = chat.live_bot_messages()
        self.assertEqual(len(live), 1, "the old board is deleted once the new one is sent")
        self.assertGreater(live[0].message_id, second.message_id)
        self.assertIn(2, chat.deleted)
        self.assertIn("b.mp4", live[0].text)

        for e in (a, b):
            e.state, e.remote = "done", f"Telegram/{e.name}"
        board.notify()
        await asyncio.wait_for(runner, timeout=2.0)
        self.assertIn(first.message_id, chat.deleted)
        self.assertIn(second.message_id, chat.deleted)
        live = chat.live_bot_messages()
        self.assertEqual(len(live), 1)
        self.assertIn("全部完成", live[0].text)

    async def test_failed_files_keep_their_message(self):
        chat = FakeChat(9010)
        ok_msg, bad_msg = chat.message("ok.mp4"), chat.message("bad.mp4")
        board = self.bot.ChatBoard(chat.chat_id, ok_msg)
        board.add("ok", "ok.mp4", source=ok_msg).state = "done"
        board.add("bad", "bad.mp4", source=bad_msg).state = "failed"
        await board._delete_saved_sources()
        self.assertEqual(chat.deleted, [ok_msg.message_id])

    async def test_album_waits_for_all_its_files(self):
        chat = FakeChat(9011)
        link = chat.message("https://t.me/c/1/2")
        board = self.bot.ChatBoard(chat.chat_id, link)
        one = board.add("1", "1.jpg", source=link)
        two = board.add("2", "2.jpg", source=link)
        one.state, two.state = "done", "active"
        await board._delete_saved_sources()
        self.assertEqual(chat.deleted, [])
        two.state = "done"
        await board._delete_saved_sources()
        await board._delete_saved_sources()
        self.assertEqual(chat.deleted, [link.message_id])

    async def test_group_without_delete_right_stops_trying(self):
        chat = FakeChat(-1001234567890, deletable=False, bad_request=self.bot.BadRequest)
        m1, m2 = chat.message("1.mp4"), chat.message("2.mp4")
        board = self.bot.ChatBoard(chat.chat_id, m1)
        board.add("1", "1.mp4", source=m1).state = "done"
        board.add("2", "2.mp4", source=m2).state = "done"
        with self.assertLogs("crypta-telegram", level="WARNING") as logs:
            await board._delete_saved_sources()
        self.assertEqual(len(logs.output), 1, "one refusal, then no more attempts")
        self.assertFalse(board._can_delete)
        self.assertEqual(chat.deleted, [])

    async def test_delete_source_can_be_turned_off(self):
        self.bot.DELETE_SOURCE = False
        chat = FakeChat(9012)
        m = chat.message("a.mp4")
        board = self.bot.ChatBoard(chat.chat_id, m)
        board.add("a", "a.mp4", source=m).state = "done"
        await board._delete_saved_sources()
        self.assertEqual(chat.deleted, [])


if __name__ == "__main__":
    unittest.main()
