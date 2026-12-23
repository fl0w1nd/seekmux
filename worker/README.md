# seekmux

The worker of a [SeekMux](https://github.com/fl0w1nd/seekmux) self-hosted
fetcher. It reads pages for the gateway in a browser where you are signed in
(Chrome, Edge or another Chromium), through
[OpenCLI](https://github.com/jackwener/opencli): X and Reddit posts
through OpenCLI's site adapters, other pages as they render. It also runs the
gateway's `x_search` tool: X's own search, in that browser.

## Use

1. On the gateway's console, open **提供商** (Providers), create a fetcher
   with **新建抓取器** or add a worker to one, and copy the worker's token.
2. Install the OpenCLI Browser Bridge extension
   ([Chrome Web Store](https://chromewebstore.google.com/detail/opencli/ildkmabpimmkaediidaifkhjpohdnifk),
   or unpacked from [OpenCLI's releases](https://github.com/jackwener/opencli/releases))
   in the browser profile to read with, and keep that profile open.
3. Run the worker (Node.js 22.4 or later):

   ```bash
   npx seekmux --server https://your-gateway --token <worker token>
   ```

4. To not have to keep the browser open (macOS and Windows), choose the profile
   under the worker on the console and switch on **自动启动** (auto start). The
   worker then opens it when it starts and when a page or search finds it
   closed.

Once the gateway accepts them, the server and token are saved to
`~/.config/seekmux/worker.json` (`%APPDATA%\seekmux\worker.json` on Windows,
`$SEEKMUX_CONFIG_DIR` when set), readable by you alone. After that, run it
with no options:

```bash
npx seekmux
```

Which browser and directory a profile was found in is kept next to that file,
in `browsers.json`. The worker opens only the browsers listed there; the
gateway cannot name a program or a path. macOS asks whether the worker may
read the browser's data, which it needs to find the profile: allow it. Without
it only auto start is unavailable.

The worker connects to the gateway's `/worker` endpoint over a WebSocket and
reconnects when the connection drops, so the machine needs no open port. It
stops when the gateway refuses its token (the token was changed or the worker
removed), or when another worker connects with the same token.

| Option | Environment | |
| --- | --- | --- |
| `--server` | `SEEKMUX_SERVER` | The gateway's address |
| `--token` | `SEEKMUX_WORKER_TOKEN` | The worker's token |
| `--slots` | | Pages read at once, 1 or 2 (default 1) |
| `--forget` | | Delete the saved server and token, then exit |

OpenCLI is a dependency of this package, so nothing else needs installing.

## License

MIT
