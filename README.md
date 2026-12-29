# Tau UI

Tau UI is a standalone, phone-first web client for `tau daemon`. It uses Go templates and HTMX for the instance list, conversation, and forms. It doesn't serve or use Tau's bundled web interface, and it doesn't need Node.js or an Android SDK to run.

<a href="http://tau-ui.losinggeneration.com/tau-ui.png"><img src="http://tau-ui.losinggeneration.com/tau-ui.png" width="480" alt="Tau UI — the instance sidebar on the left, an active conversation on the right"></a>

## Scope

Tau UI is a personal project. I wrote it for my own use, and I have no desire to turn it into a community project. Fork it (or rewrite it in Rust, after all, that's what all the cool kids are doing now-a-days. Who would possibly rewrite something in Go when Rust exists?) and modify it however you want. The [Universal Permissive License](LICENSE) allows that, but expect the design to follow my needs, not contributions or feature requests.

## Run locally

1. Check out `tau` alongside this repo as `../tau`. Tau UI uses the [coordinated Go client](../tau/rpc/client/coordinated.go) from that checkout. The integration targets Tau revision `e2d37ca` and needs Go 1.26.6 or newer.
2. If your user doesn't already have a running coordinator, start `tau daemon` on the host. Use a build that supports coordinated instances. You don't need the daemon's `--websocket` flag.
3. From this repo, set a strong UI password and start the app:

   ```sh
   TAU_UI_PASSWORD="$(openssl rand -hex 24)"
   export TAU_UI_PASSWORD
   printf 'Tau UI password: %s\n' "$TAU_UI_PASSWORD"
   go run .
   ```

4. Open `http://127.0.0.1:8787/` and sign in as `tau` with that password. To launch an instance, open **Start an instance**, select **Browse folders**, and navigate to a project on the Tau host. Select **Use this folder** to start the instance there. To make a folder that doesn't exist yet, expand **New folder**, enter a name, and select **Create folder**. The picker opens the new folder. You can also enter the path manually and select **Start instance**.

To start an instance outside Tau's sandbox, expand **Advanced** in **Start an instance** and select **Run without sandbox**. A daemon that itself runs inside a sandbox refuses this. An unsandboxed instance shows **⚠︎** in place of its status dot and a red edge on its card, and its conversation's **Conversation** label turns the same red.

Tau's sandbox gives each instance a private `/tmp`, so a sandboxed instance can't read the files you attach until you share Tau UI's upload directory with it. Add this line to `~/.config/tau-sandbox/common`:

```text
/tmp/tau-ui ro
```

Tau UI creates `/tmp/tau-ui` when it starts. The sandbox skips paths that don't exist, so start Tau UI first, then restart any instance that was already running. If Tau UI runs with a different `TMPDIR`, use the `tau-ui` directory in there instead.

The folder picker starts in the home directory of the user running Tau UI. Use **Search by folder name** to find subfolders at any depth below the current location. Search starts with the 10 most recently changed folders, then covers three levels of every folder before going deeper. Each search checks at most 1,000 directories, including non-matches, and skips `node_modules`, `vendor`, and `target`. To include those or hidden folders, expand **Advanced** under the search box. To browse a different directory, start Tau UI with `-project-root /path/to/projects`. The picker follows up to five symbolic links along a folder path, including links that point outside the browse root. It lists hidden folders only when **Include hidden folders** is selected. You can also enter an absolute project path manually.

Run the app as the same user as `tau daemon`. Pass `-socket /path/to/tau.sock` if the daemon uses a custom socket. By default Tau UI listens only on `127.0.0.1:8787`. Use `-listen` to choose another address, for example `-listen :8787` to accept connections from other hosts.

## Config file

Tau UI reads its settings from `$XDG_CONFIG_HOME/tau-ui/config.env`, which is `~/.config/tau-ui/config.env` unless `XDG_CONFIG_HOME` says otherwise. Set `TAU_UI_CONFIG` to read a different file. The file holds one `KEY=VALUE` per line, and `#` or `;` starts a comment:

```sh
TAU_UI_PASSWORD=your-strong-password
TAU_UI_LISTEN=127.0.0.1:8787
TAU_UI_SOCKET=/run/user/1000/tau/tau.sock
TAU_UI_PROJECT_ROOT=/home/you/projects
TAU_UI_TLS_CERT=/etc/tau-ui/cert.pem
TAU_UI_TLS_KEY=/etc/tau-ui/key.pem
TAU_UI_TLS_CA=/etc/tau-ui/ca.pem
```

The file holds the password, so keep it private with `chmod 600`. Tau UI warns when other users can read it. A relative path in the file resolves against the directory that holds the file, so `TAU_UI_PROJECT_ROOT=projects` means `~/.config/tau-ui/projects` for the default location.

Once a turn ends, Tau UI guesses your next prompt. The guess shows as grey text in the empty prompt box. Press Tab or → to copy it into the box, or tap **Use suggestion** on a phone. It never sends on its own, and it needs at least two typed prompts in the session. Each guess costs one extra model call, so set `TAU_UI_SUGGEST_PROMPTS=0` to turn it off.

An environment variable beats the file, and a flag beats both. So `TAU_UI_PASSWORD=other go run .` overrides the file, and `-listen :8787` overrides `TAU_UI_LISTEN`.

## Run it as a systemd user service

Build the binary and keep it somewhere stable, then let Tau UI print a user unit:

```sh
go build -o ~/bin/tau-ui .
~/bin/tau-ui --systemd-user-unit > ~/.config/systemd/user/tau-ui.service
systemctl --user daemon-reload
systemctl --user enable --now tau-ui.service
```

The unit names the config file above, so the password and the rest of the settings live in that one file rather than in the unit. Any flag you pass while generating the unit lands in `ExecStart`, so `~/bin/tau-ui --systemd-user-unit -listen :8787` keeps that address. Run the generator from the built binary, not from `go run`, because the unit points at the binary that generated it.

The unit restarts Tau UI when it fails. Tau UI starts without a running coordinator and reconnects when the coordinator comes back, so the order of the two services does not matter.

## Open it from your phone

To serve HTTPS directly, pass a certificate and key:

```sh
./tau-ui -listen :8787 -tls-cert cert.pem -tls-key key.pem
```

Then open `https://HOST:8787/` from another device. Without TLS, the browser sends the password unencrypted, so use plain HTTP beyond loopback only on a network you trust. Tau UI logs a warning when you do.

Instead of listening on other interfaces, you can keep the default and forward a port. For a first test, set up an SSH local port forward **on the phone** from `127.0.0.1:8787` to `127.0.0.1:8787` on the Tau host. Open `http://127.0.0.1:8787/` in the phone's browser. You don't need an interactive remote shell, but the forward must stay running.

For use without an SSH tunnel, put a **private HTTPS reverse proxy** in front of Tau UI. Forward to `127.0.0.1:8787` on the host and keep the public-facing request host intact. Keep the endpoint restricted to your devices, preserve Basic authentication, and don't publish the loopback HTTP port. The UI password grants control of the Tau user's instances. Use HTTPS or the encrypted SSH forward for off-host access.

The phone only talks to Tau UI. Tau UI calls the daemon's local Unix socket. A native Android client can still use the [daemon's coordinated WebSocket bridge](../tau/rpc/server/coordbridge.go) later.

### Open without the address bar in Firefox on Android

1. Serve Tau UI over HTTPS. To offer your local CA certificate as a download, add `-tls-ca tls/ca.pem` to the server command. Open `https://HOST:8787/ca.crt` on your phone to download `tau-ui-ca.crt` without signing in. If the CA isn't trusted yet, verify the downloaded certificate's SHA-256 fingerprint against the original on the server before installing it (`openssl x509 -in tls/ca.pem -noout -sha256 -fingerprint`). In Android Settings, search for **Install a certificate**, select **CA certificate**, and choose the downloaded file.
2. Restart Firefox and open Tau UI at an HTTPS address that matches the server certificate. Make sure Firefox loads the page without a certificate warning.
3. In the Firefox menu, select **Add app to Home screen**, then launch Tau UI from the new icon. A plain **Add to Home screen** shortcut opens a browser tab instead. If you made one before, replace it.

The standalone window hides Firefox's address bar without changing Tau UI's layout. It still needs a connection to the Tau host.

## What you can do

- Pick up work from the **Instances** sidebar. Tau UI groups instances by state, and a group appears only when it has an instance:
  - **Needs attention**: a failed run, a state Tau UI doesn't recognize, or a new usage limit. Select **Dismiss** on a usage limit to move it to **Waiting**. If you reset a limit before the time it shows, send `/retry` to try again now. Once that reply starts, Tau retries every other instance waiting on the same provider's limit. It stays there across retries and Tau UI restarts until the run ends or hits a limit from another provider. Tau UI stores dismissals and deferrals in `$XDG_STATE_HOME/tau-ui/dismissed-limits.json`, or `~/.local/state/tau-ui/dismissed-limits.json` if `XDG_STATE_HOME` isn't set.
  - **Needs input**: the run finished, or Tau is waiting on a dialog. Select **Defer** if you've seen it but won't act on it yet. The instance moves to **Waiting** until its state changes, such as when a new run starts or another dialog opens.
  - **Working**: running, retrying after a provider error, or waiting for a plugin to resume it, such as when background subagents finish.
  - **Waiting**: paused, deferred, or asleep on a dismissed usage limit.
  - **Disconnected**: the worker lost its link to the coordinator.
  - **Done**: exited workers that Tau still has in its registry. This group starts collapsed. Select **Resume** on a Done card that has a session to start that session again in the same directory and open the instance it starts.

  Your browser remembers whether you leave **Working** and **Waiting** open. Above the groups, **Needs you** lists every instance in **Needs attention** and **Needs input** with its project, or its folder outside every project, so you can jump to one without scrolling. The cards in the groups below keep their actions.

- Switch the sidebar to **Projects** to group instances by project. A project is a named directory on the Tau host, listed as a row with its running instance count. Select a project to open it, even when nothing runs in it: the sidebar becomes the same grouped list as **Instances**, scoped to that project, with the project's name beside the selector and **Start an instance** set up for the project's directory. Selecting an instance in the list opens its conversation without leaving the project, and starting one from **Start an instance** opens it there too. Selecting a project, or switching between **Instances** and **Projects**, swaps the sidebar in place without reloading the page. The address follows, so a refresh reopens the view and the browser's Back button returns to the view before it. Select **Projects** again to go back to the list. **Add a project** stores a directory with an optional name that defaults to the folder's name; **Remove project** forgets it, and its instances keep running. Tau UI stores projects in `$XDG_STATE_HOME/tau-ui/projects.json`, or `~/.local/state/tau-ui/projects.json` if `XDG_STATE_HOME` isn't set.

- With nodes configured, filter the sidebar by machine. Select **Machines: All machines** above the list and check the machines to show. Each row shows the machine's health, platform, and what runs there; select **Only** to show just that machine. The filter applies to **Instances**, **Needs you**, **Projects**, and a project's own list, and your browser remembers it. When it shows exactly one other machine, **Start an instance** starts there by default. Project rows name the machines their instances run on, and **Needs you** names each instance's machine. Select **Machines** at the top of the sidebar to see every machine: whether Tau can reach it, its platform, sandbox, Tau version, when Tau last heard from it, and which projects run there. None of this shows with only one machine.
- Use **Rename**, **Stop**, or **Restart** on an instance card. Clear the name in **Rename** to go back to the session or project name. On a narrow screen, tap **Instances** to open the full-screen list. Restart resumes the same session and requires a daemon that supports session-preserving restart. The page follows the restart to the new instance without reloading, and so do other open tabs and devices. Each keeps its unsent message and attachments. A worker running an older Tau build shows **⚠ ⟳** next to its status. Select it to restart that worker on the current build. Tau UI asks first if the worker may have a run in progress. **Stop** asks for confirmation only then too. **Resume** on a Done card works like Restart: the Done instance stays listed and the session continues in a new instance, which opens right away.
- Select **Notify me** at the top of the **Instances** list to get a browser notification when an instance goes from **Working** to any other state. Select the notification to open the instance. A usage limit you dismissed doesn't notify again after each retry. Tau UI must be open in at least one tab, which can be in the background, but a phone that suspends the browser also stops notifications. The button shows only until you answer the browser's permission prompt; to change your answer, use the browser's site settings. Browsers allow notifications only over HTTPS or on `127.0.0.1`.
- Read Markdown messages with syntax-highlighted fenced code. Tau UI renders both on the server and sends HTML fragments to HTMX. Tool runs have their own rows in the transcript. Expand a row to see its arguments and output or live progress. Images you send appear inline. Text attachments appear in filename-labeled code blocks, with syntax highlighting for supported languages and plain text for unknown languages or large files.
- Send a prompt, queue a follow-up, interrupt a run, or answer a pending input request. In the message box, press **Control+Enter** (**Command+Enter** on macOS) to send. **Enter** inserts a newline. When Tau is working, **Send** steers the current turn and **Follow up** queues a later message. **Send now** (**Shift+Control+Enter**) doesn't wait for the turn to end: it stops a reply that's still streaming and keeps what it wrote so far, or lets the running tool finish and skips the rest, then sends your message. It also ends a wait on a usage limit and retries with your message.
- Open **Queued messages** above the composer to see waiting follow-ups and steering messages. Select **Send now** next to a message to send it right away, ahead of the rest of the queue. Select **Remove** next to a message to discard it without pausing the queue or interrupting the current run. Select **Edit** to change one pending message, or **Edit all** to change them together. Edits keep each message's queue position and attachments. Tau pauses the whole queue while the editor is open, then resumes it when you save or cancel. If the page closes during an edit, the queue stays paused until you select **Resume**. Older workers might not support removing, pausing, or editing queued messages. Rebuild Tau and replace the worker if a control is missing.
- Select **Attach files** or paste a screenshot into the composer. To take a file out before sending, select **Remove** next to its name. Tau UI hands each file to Tau through a temporary file on the host, so only Tau's own rules apply to attachments. Message text must fit Tau's 1 MiB message limit; attach longer text as a file. Clipboard image paste depends on the browser.
- Change the session from the conversation. The chip at the top right shows the model, thinking level, and how full the context is. Select the chip, or **⋯** next to **Send**, to open the controls:
  - **Session**: context, cost, and message count, plus the 5-hour and weekly Claude limits when a Claude Agent model is selected and Tau has reported them. The same limits show as small chips beside the model chip in the header (on a phone, tap the title to see them); select them, or type `/usage`, to open this tab. Rename the instance or session. Set auto-compaction, auto-retry, and how queued messages are delivered. Compact the history, retry the last run, copy the last reply, export the session as HTML, fork or forget from a message, reload plugins, or start a new session.
  - **Model**: thinking level and the model, with search and your scoped models.
  - **History**: resume, pin, or unpin a saved session. **Resume** switches this instance to a session saved on its own machine, whichever machine the instance runs on. With nodes configured, the list also shows the project's sessions saved on the other machines and names any machine Tau couldn't reach. A badge next to each session's name shows the machine it's saved on, and a copied session says which machine it was copied from. **Resume on** copies such a session to the instance's machine as a new session and starts an instance there. The original stays where it was. The copy uses the machine's project directory as it is, without syncing, and asks first if that machine doesn't trust the project yet. This needs a Tau daemon from `96cf84a` or later. The worker loads the session before it registers. A large session on a slow machine can take minutes to load. A Tau daemon from `a9312bc` or later gives the worker up to ten minutes to register. An older daemon stops the worker after twenty seconds. Tau UI waits up to ten minutes for the copy and launch together.
  - **Tools**: turn MCP servers and plugins on or off, reconnect a server, or sign in to one. A sign-in link appears in the conversation as an input request.

  Type **/** in the message box to pick a command. Commands that need no extra UI, such as `/compact`, `/retry`, and `/new`, run when you send them, and text after `/compact` becomes its instructions. Commands with choices, such as `/model`, open the matching control. Tau adds skill, prompt, and plugin commands to the message so you can type their arguments. Session settings apply to the current session and reset when you start or resume another. Some controls need a Tau build that reports them; older workers show a note instead.

- Type **@** in the message box to refer to a file or folder in the instance's project. Tau UI asks the instance for matching paths as you type. Select a folder to keep going into it, or a file to finish. When you send the message, the instance attaches each `@path` from its own disk, and a folder becomes a reference to its path. A path that doesn't exist stays as plain text. Paths are relative to the instance's working directory. You can also use `~/` or an absolute path. Suggestions and attaching need a Tau build from `d5fcb83` or later. On older workers, Tau UI sends `@` text as typed.
- Tau UI resumes updates after a dropped connection. While the page is visible, the conversation and the instance list update as Tau reports changes, at most a few times a second. When a message, command, or output is too long for a refresh, Tau UI shows a preview. Select **Show full content** to load the rest into that message. The app keeps unsent text in the current browser tab and clears the composer only after Tau acknowledges the send. It doesn't automatically retry sends.

Tau UI sees coordinator-managed instances, not standalone Tau processes. To resume a saved session, use **History** in the controls of an instance in the same project, or **Resume** on the Done card of that session. HTMX 4.0.2 and its SSE extension are [vendored with their license](web/htmx.LICENSE).

Tau UI needs a browser that supports the CSS `:has()` selector: Chrome or Edge 105, Safari 15.4, Firefox 121, or a later version of any of them. An older browser can't update the instance list.

## Run checks

```sh
go test -race ./...
go vet ./...
```

If Node.js is available, run `node --test tests/*.test.cjs` to check the browser scripts.

The integration test exercises the HTTP app against a fake coordinator on a Unix socket. On a physical phone, check that the composer stays usable with the keyboard open, and that a reply continues updating after you lock and unlock the phone.

## License

Tau UI is licensed under the [Universal Permissive License (UPL), Version 1.0](LICENSE), the same license as Tau.
