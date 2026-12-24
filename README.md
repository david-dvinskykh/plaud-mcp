# plaud-mcp

An MCP server for [Plaud](https://web.plaud.ai). It uses the same private API as the Plaud web app, so an assistant can upload recordings, start transcription and summaries, edit and organise them, search, export, and ask Plaud's own AI about them.

One static Go binary, stdio transport only.

> This is not an official Plaud product. The API is undocumented and can change without notice.

## Install

```sh
git clone https://github.com/david-dvinskykh/plaud-mcp
cd plaud-mcp && go build -o plaud-mcp .
```

`ffmpeg` is optional. Plaud imports only mp3, ogg and opus; with ffmpeg installed the server converts wav, m4a, flac, mp4 and other formats by itself.

## Sign in

The server needs its own Plaud session. Plaud replaces the refresh token each time it is used, so a token shared with an open browser would sign one of them out.

**Account created with Google or Apple**

1. Open a private browser window, go to https://web.plaud.ai and sign in.
2. Open the developer console on that page and run:

   ```js
   copy(JSON.parse(localStorage["pld_session.tokens"]).byWsId[JSON.parse(localStorage["pld_session.workspace"]).currentId].refreshToken)
   ```

3. Put the copied value into the `PLAUD_REFRESH_TOKEN` environment variable of the server.
4. Close the private window without signing out.

The value works once. After the first call the server keeps the current session in its own encrypted file and renews it. If the server is not used for about 30 days the session ends: repeat the steps.

Treat the token like a password. Do not send it in a chat.

**Account created with an email address**

Call `plaud_login_send_code`, then `plaud_login_verify` with the code from the email. For a Google or Apple account this route opens a different, empty account.

## Configuration

| Variable | Meaning |
| --- | --- |
| `PLAUD_REFRESH_TOKEN` | Starts the session, see above |
| `PLAUD_STATE_DIR` | Where the encrypted session is kept. Default `/var/lib/plaud-mcp`, or the user config directory when that is not writable. Must survive restarts |
| `PLAUD_STATE_KEY` | Passphrase for the session file. Without it a random key is stored next to the file |
| `PLAUD_API_BASE` | API host of your region. Default `https://api-euc1.plaud.ai` |
| `PLAUD_TIMEZONE` | Your time zone, e.g. `Europe/Warsaw`. Default `UTC` |
| `PLAUD_LOCAL_DIR` | Directory `plaud_upload` may read files from. Unset turns local files off |

```json
{ "mcpServers": { "plaud": { "command": "plaud-mcp", "env": { "PLAUD_REFRESH_TOKEN": "...", "PLAUD_TIMEZONE": "Europe/Warsaw" } } } }
```

## Tools

| Area | Tools |
| --- | --- |
| Session | `plaud_session`, `plaud_login_send_code`, `plaud_login_verify`, `plaud_logout` |
| Read | `plaud_list_recordings`, `plaud_get_recording`, `plaud_get_transcript`, `plaud_get_notes`, `plaud_get_audio_url`, `plaud_export`, `plaud_search`, `plaud_list_unread` |
| Add and edit | `plaud_upload`, `plaud_attach_file`, `plaud_rename_recording`, `plaud_edit_transcript`, `plaud_rename_speaker`, `plaud_edit_summary`, `plaud_trim_audio`, `plaud_merge_recordings` |
| AI | `plaud_transcribe`, `plaud_summarize`, `plaud_add_note`, `plaud_task_status`, `plaud_ask`, `plaud_list_chats`, `plaud_get_chat`, `plaud_delete_chat` |
| Folders | `plaud_list_folder`, `plaud_create_folder`, `plaud_rename_folder`, `plaud_move`, `plaud_trash`, `plaud_list_trash`, `plaud_restore` |
| Templates | `plaud_list_templates`, `plaud_search_templates`, `plaud_get_template`, `plaud_create_template`, `plaud_update_template`, `plaud_delete_template` |
| AutoFlow rules | `plaud_list_rules`, `plaud_create_rule`, `plaud_update_rule`, `plaud_delete_rule` |
| Vocabulary and account | `plaud_list_vocabulary`, `plaud_add_word`, `plaud_update_word`, `plaud_delete_words`, `plaud_list_speakers`, `plaud_account`, `plaud_options` |

Left out on purpose: deleting recordings from the trash for good, public share links, payment and sign-in settings.
Not covered yet: artifacts made by Plaud's assistant and its scheduled tasks.

## Safety

- The session is sent only to `https` hosts on `plaud.ai`. Tokens never appear in tool answers, errors or logs.
- Writes are never repeated automatically. Edits carry the version they are based on, so a change made elsewhere in the meantime is not overwritten.
- `file_url` must be a public https address; links into private networks are refused.

## Development

```sh
go vet ./... && go test -race ./...
```

The tests run against a local imitation of the API built from requests observed in the web app. They need no Plaud account.
