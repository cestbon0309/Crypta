# 服务器 API

所有接口都需要 `Authorization: Bearer <令牌>`。令牌有两种：

- 管理令牌：`crypta token` 查看，给进度网页和插件用。同一台机器上的插件可以直接读数据卷里的 `/data/admin-token`。
- 设备令牌：手机配对时生成，`crypta revoke <id>` 可以单独吊销。

## 下载插件怎么接入

插件和核心共享一个下载目录（容器里是 `/downloads`）。一个插件要做的只有两步：

1. 把下载好的文件放到 `/downloads` 下面；
2. 告诉核心去加密上传：

```http
POST /api/transfers
{"kind": "upload", "local": "telegram/123/video.mp4", "remote": "Telegram", "deleteSource": true}
```

- `local`：相对 `/downloads` 的路径（只接受这个目录里的文件）
- `remote`：网盘里的目标文件夹，不存在会自动创建
- `deleteSource`：上传成功后删除本地文件

如果只是一个链接，交给核心自己下载：

```http
POST /api/transfers
{"kind": "url", "url": "https://example.com/file.zip", "remote": "Downloads"}
```

PikPak 网盘里的文件或文件夹也用同一个接口，链接写成 `pikpak:/网盘路径`（服务器要先在 `.env` 里填 `PIKPAK_USERNAME` 和 `PIKPAK_PASSWORD`）：

```http
POST /api/transfers
{"kind": "url", "url": "pikpak:/Movies/video.mkv", "remote": "Downloads"}
```

核心用 pikpakcli 把它下载到 `/downloads/pikpak/`，再给里面每个文件各建一个上传任务，文件夹结构保持不变。

经百度网盘下载的链接也用同一个接口（服务器要先在 `.env` 里填 `BAIDU_COOKIES`，或 `BAIDU_BDUSS` 和 `BAIDU_STOKEN`）：

```http
POST /api/transfers
{"kind": "url", "url": "https://pan.baidu.com/s/1xxxxxxx?pwd=abcd", "remote": "Downloads"}
{"kind": "url", "url": "magnet:?xt=urn:btih:…", "remote": "Downloads"}
{"kind": "url", "url": "ed2k://|file|name|size|hash|/", "remote": "Downloads"}
{"kind": "url", "url": "baidu:https://example.com/file.zip", "remote": "Downloads"}
```

- 百度分享链接必须带 4 位提取码，写成 `?pwd=abcd`，或者在链接后面跟「提取码: abcd」。
- `magnet:`、`ed2k://`、`ftp://` 链接交给百度网盘离线下载；`http(s)` 直链默认由核心自己下载，前面加 `baidu:` 才走百度离线下载。
- 任务的 `kind` 是 `baidu`，`phase` 依次是 `saving`（转存分享）或 `offline`（百度离线下载中），然后 `downloading`。核心用 BaiduPCS-Go 把文件放进网盘的 `/crypta/任务ID/`，下载到 `/downloads/baidu/`，再给每个文件各建一个上传任务（它们的 `parent` 是这个任务的 ID），最后把网盘里的这个文件夹删掉（进回收站）。
- `GET /api/status` 的 `baidu` 说明服务器有没有启用它。

插件自己下载要花时间的话，可以先把任务挂出来，让下载进度也显示在 App 和进度网页里：

```http
POST /api/transfers
{"kind": "upload", "pending": true, "name": "video.mp4", "size": 1500000000, "remote": "Telegram"}

POST /api/transfers/{id}/progress      下载期间随时调用；返回任务，state 变成 canceled 说明用户取消了
{"done": 420000000, "size": 1500000000}

POST /api/transfers/{id}/ready         文件已放进 /downloads，开始加密上传
{"local": "telegram/123/video.mp4", "deleteSource": true}

POST /api/transfers/{id}/fail          下载失败
{"error": "原因"}
```

返回值里的 `id` 用来查进度。`plugins/telegram/bot.py` 是一个完整的例子。

## 任务

| 接口 | 说明 |
| --- | --- |
| `GET /api/transfers` | 全部任务：`state`（queued / running / paused / done / failed / canceled）、`phase`（downloading / uploading）、`size`、`done`、`speed`、`error` |
| `POST /api/transfers/{id}/pause` `resume` `cancel` `remove` | 控制任务；`resume` 也用于重试失败的任务 |
| `POST /api/transfers/clear` | 清除已结束的任务 |

进度网页（`GET /`）只是这几个接口的一个界面，以后做看板可以直接读 `GET /api/transfers`。

## 文件

| 接口 | 说明 |
| --- | --- |
| `GET /api/list?path=a/b` | 列出文件夹（解密后的名字和大小） |
| `POST /api/mkdir` `{"path"}` | 新建文件夹 |
| `POST /api/move` `{"from","to"}` | 重命名或移动 |
| `POST /api/delete` `{"path"}` | 移到回收站 |
| `GET /api/file?path=...` | 读取解密后的内容，支持 `Range` |
| `GET /api/media?path=...` | `{"splitTracks": true, "audioTracks": 1}`：MP4 的音频和视频存放位置相距很远，播放器要为两条轨道各开一个连接 |

## 配对

`POST /api/pair` `{"code","name"}` 是唯一不需要令牌的接口：用 `crypta pair` 生成的一次性配对码（10 分钟有效）换取设备令牌和打开加密文件夹所需的配置。
