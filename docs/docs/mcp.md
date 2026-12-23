# AI access (MCP)

DashDen has a built-in [MCP](https://modelcontextprotocol.io) server, so an AI app can read your dashboard and answer things like "what's still on the shopping list?" or "is anything down?". It's off by default and read-only: it can't tick off a task, press a button or change a setting.

## Turning it on

1. Make a token for each person who wants to use it:

   ```sh
   docker exec dashden dashden secret:make
   ```

2. Put it in `config/.env`, so it stays out of the config file:

   ```sh
   SAM_MCP_TOKEN=the-token-you-made
   ```

3. Add the `mcp` block to `dynacat.yml`:

   ```yaml
   mcp:
     enabled: true
     tokens:
       - user: sam
         token: ${SAM_MCP_TOKEN}
   ```

The address is your dashboard's address followed by `/api/mcp`.

| Name | Type | Required | Default |
| ---- | ---- | -------- | ------- |
| enabled | boolean | no | false |
| tokens | array | yes, when enabled | |

Each entry under `tokens` has:

| Name | Type | Required | Notes |
| ---- | ---- | -------- | ----- |
| user | string | yes, unless the dashboard has no sign-in | A username from `household.members` or `auth.users` |
| token | string | yes | At least 24 characters, and different for every entry |

## Connecting an app

The app has to support MCP over HTTP with an `Authorization: Bearer <token>` header. For Claude Code:

```sh
claude mcp add --transport http dashden https://dash.example.com/api/mcp --header "Authorization: Bearer the-token-you-made"
```

An app that can only sign in through OAuth can't connect.

> [!NOTE]
>
> If Tinyauth or another forward-auth proxy sits in front of DashDen, it answers before DashDen does and the app can't get through. Let `/api/mcp` skip the proxy's sign-in; DashDen refuses every request there without a valid token. Use HTTPS if the address can be reached from outside your home.

## What it can read

A token sees what its person sees on the dashboard. Pages and widgets limited with `allowed-users` or `allowed-groups` don't exist for anyone else, and personal to-do lists only show up for their owner. Groups come from the person's [household](household.md) role and groups; groups that only your sign-in service knows about don't count.

| Tool | What it returns |
| ---- | --------------- |
| `list_pages` | Pages, and the widgets on them with their errors |
| `read_page` | What every widget on a page shows, shortened |
| `read_widget` | One widget, with longer lists and texts |
| `read_todos` | To-do lists with `storage: server`. Lists kept in the browser can't be read |
| `read_calendar` | Movie and episode releases for a month, from the calendar widgets |

Reading follows each widget's `cache`, so an app that asks often doesn't make DashDen contact your services more often. Passwords, API keys and the config itself are never included.

> [!CAUTION]
>
> Whatever a tool returns goes to the AI app and the company behind it. Widgets also show text written by others, such as headlines and posts, which could try to steer the AI. That can't change anything in DashDen, but keep it in mind if the same AI app can also act elsewhere.

## Taking access away

Remove the entry, or change the token. Removing the person from the household and from `auth.users` ends their token too, and renaming them in Settings keeps it working.
