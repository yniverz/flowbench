[![License: NCPUL](https://img.shields.io/badge/license-NCPUL-blue.svg)](./LICENSE.md)
[![ci](https://github.com/yniverz/flowbench/actions/workflows/ci.yml/badge.svg)](https://github.com/yniverz/flowbench/actions/workflows/ci.yml)

# flowbench

**A workbench for ComfyUI workflows.** Drop in any workflow exported from ComfyUI, mark which values you want to
change, and get a clean form for it – with an image library for reference photos, a gallery of every run with the
exact settings used, and side-by-side comparison. Made for trying out many workflows without opening the node editor.

* 🧩 **Any workflow** – ComfyUI's *Export (API)* JSON, or simply a PNG that ComfyUI generated (the workflow is read from it)
* 🏷️ **Inputs from node titles** – `in:prompt`, `in:seed`, `in:ref2?` … or pick them in the built-in input editor
* 🎛️ **Proper form fields** – text, numbers with ranges, dropdowns with the models/samplers your ComfyUI actually has, random seeds
* 🎵 **Images, video and audio** – results of any kind, songs get a player with waveform; audio files work as inputs too (LoadAudio), e.g. to restyle or vary a clip
* 🖼️ **Image library** – upload many photos once (each shows up at once with a progress bar), group them in sets (e.g. one per person), pick them for image inputs
* ➖ **Optional images** – leave `in:ref3?` empty and the image node, and whatever depends on it, is removed before queueing
* 📜 **Run history** – every result with its values, the exact prompt sent to ComfyUI, notes and stars; rerun or load the settings back; select several (or all shown) to compare or delete them at once
* ⚖️ **Compare** – up to four runs side by side, differing settings highlighted
* 💬 **Prompt assistant** (optional, with a local [Ollama](https://ollama.com)) – the *Assist* tab: describe a rough idea,
  attach reference images, and a language model asks about anything unclear, then writes detailed values for the chosen
  workflow (prompt, lyrics, size …) and **generates right away** – the result appears in the conversation and is shown
  to the model with your next message, so "darker, and closer" just works. The selected workflow is only the preferred
  one: attach a photo and ask for a change, and it switches to an editing workflow (results can be edited further). Switch off *auto-generate* to only get the
  values (then *Generate* or *Use in Generate* by hand). It only writes creative fields and leaves sampler settings alone;
  answers keep being written when you leave the page. Not a general chatbot – every conversation is about one workflow.
* ⚡ **Live progress** via ComfyUI's websocket, batches of up to 50 runs, cancel / stop
* 🌑 Quiet dark UI on an animated dot grid (follows the system light/dark setting; respects reduced motion)
* 🐳 Single static binary, distroless image, runs as non-root; no database (JSON files on a volume)

## Quick start

```yaml
# compose.yml
services:
  flowbench:
    image: ghcr.io/yniverz/flowbench:0.1
    restart: unless-stopped
    ports: ["8080:8080"]
    environment:
      FLOWBENCH_COMFYUI_URL: http://192.168.1.50:8188
    volumes:
      - data:/data
volumes:
  data:
```

Open `http://localhost:8080`, go to **Workflows** and drop a workflow file.

flowbench has **no passwords of its own**. Run it on a trusted network or behind an authenticating reverse proxy
(e.g. an SSO proxy). With `FLOWBENCH_PROXY_KEY` set, every request must carry that value in the `X-Flowbench-Key`
header, so only your proxy (which adds the header) can reach it. ComfyUI itself has no authentication either –
ideally only flowbench may reach its port.

## Users

Without further settings flowbench is single-user. To have users, let the authenticating proxy pass the signed-in
user's identity in a header and name it in `FLOWBENCH_USER_HEADER` – e.g. NetBird's reverse proxy sends
`X-NetBird-User` (the email) on every request behind SSO. The header is only trusted together with
`FLOWBENCH_PROXY_KEY` (flowbench refuses to start otherwise), because only the proxy knows that key.

* Users are created on their first visit; there is nothing to register.
* **Everything a user generates or uploads is private**: library, sets, runs and results live in their own folder, and
  live updates only go to their own browser tabs. Others only see that the shared ComfyUI queue has N prompts ahead.
* **Admins** (`FLOWBENCH_ADMINS`, plus anyone an admin promotes on the **Users** page) manage the workflows. Other users
  can run them but not import, edit, rename or delete them. Unticking **active** on a workflow hides it from the
  Generate form for everyone (no new runs) without deleting it; tick it again to bring it back.
* The **Users** page shows admins activity only – when, how many runs, how long, how big, which workflow – never prompts,
  settings or images.
* "Stop current" stops only your own image; admins can stop any.
* Data from a single-user installation is moved to the first entry of `FLOWBENCH_ADMINS` on the first start.

## Getting a workflow in

1. Build or open the workflow in ComfyUI and check that it runs.
2. Mark the values you want in the form: double-click a node title and append a marker, e.g. rename
   *CLIP Text Encode* to `Positive in:prompt`.
3. *Workflow → Export (API)* and drop the file on flowbench's **Workflows** page.

You can also skip step 2 and use **Edit inputs** in flowbench: it lists every value of every node; give the ones you
want a form name. A PNG generated by ComfyUI works as well – it carries the API workflow in its metadata.

### Markers

| Marker | Meaning |
|---|---|
| `in:prompt` | The field named `prompt` – or, if the node has no such field, its only value field (or the obvious one: `text` of CLIP Text Encode, `image` of Load Image, `value` of primitives) |
| `in:size@width` | Explicitly the field `width`, shown as `size` |
| `in:ref2?` | Optional image. Left empty, the Load Image node is removed; links into optional inputs are dropped, nodes that *require* it are removed too |
| same name on several nodes | One form field that sets all of them (e.g. `in:seed` on two samplers) |

A node title may hold several markers (`Latent in:width in:height`). Names containing `seed` get a *random* checkbox.
Field types, ranges and dropdown options come from ComfyUI's `/object_info`; press **Refresh from ComfyUI** after
installing models or custom nodes.

## Configuration

| Variable | Default | |
|---|---|---|
| `FLOWBENCH_COMFYUI_URL` | `http://127.0.0.1:8188` | ComfyUI base URL |
| `FLOWBENCH_LISTEN` | `:8080` | listen address |
| `FLOWBENCH_DATA` | `/data` | library, run history, workflows |
| `FLOWBENCH_WORKFLOWS` | `$FLOWBENCH_DATA/workflows` | workflow folder (plain `*.json`, edit or sync it as you like) |
| `FLOWBENCH_TITLE` | `flowbench` | page title |
| `FLOWBENCH_PROXY_KEY` | – | require this value in the `X-Flowbench-Key` header |
| `FLOWBENCH_USER_HEADER` | – | header with the signed-in user's identity, e.g. `X-NetBird-User` (enables users) |
| `FLOWBENCH_ADMINS` | – | comma-separated identities that are always admins |
| `FLOWBENCH_OLLAMA_MODEL` | – | default model for the Assist tab (a model picked in the browser wins); empty = the largest model that can see images |
| `FLOWBENCH_OLLAMA_URL` | – | Ollama server for the prompt assistant, e.g. `http://127.0.0.1:11434`, or several separated by commas (their models form one list; a server that is off is left out); empty = no Assist tab. Models with vision see attached images, models with thinking can reason first |

### Data layout

```
/data/workflows/<name>.json                  API-format workflows, shared (deleted ones go to workflows/.trash/)
/data/workflow-state.json                    which workflows are deactivated
/data/users.json                             known users and their admin flag
/data/users/<user>/library/<id>.<ext|json>   a user's images (id = content hash), thumbnails, metadata
/data/users/<user>/runs/<run>/run.json       values, status, outputs of a run
/data/users/<user>/chats/<chat>.json         prompt assistant conversations (attachments stay in the library)
/data/users/<user>/runs/<run>/prompt.json    the exact graph sent to ComfyUI
/data/users/<user>/runs/<run>/out-1.png      results (copied from ComfyUI, so cleaning its output folder is fine)
```

`<user>` is `local` in single-user mode, else a hash of the identity.

Library images are uploaded to ComfyUI (`input/flowbench/`) only when a run uses them.

## Development

```sh
FLOWBENCH_COMFYUI_URL=http://192.168.1.50:8188 FLOWBENCH_DATA=./data FLOWBENCH_LISTEN=127.0.0.1:8080 go run ./cmd/flowbench
go test ./...
```

The web UI is plain HTML/CSS/JS in `internal/server/web` (embedded, no build step). Release: push a tag `vX.Y.Z`;
GitHub Actions builds `ghcr.io/yniverz/flowbench:X.Y.Z` for amd64 and arm64.

## License

[NCPUL](./LICENSE.md) – free for non-commercial use.
