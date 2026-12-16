# GoHomeAssistant

Open **GoHomeAssistant** in the sidebar (administrators only). Create a
project with **+ new project**. Every project is a small Go program that
reacts to your entities:

```go
ent.BinarySensor.FrontDoor.OnChange(func(ch ha.StateChange) {
	if ent.BinarySensor.FrontDoor.IsOn() {
		ent.Light.Hall.TurnOn(p.LightTurnOn{BrightnessPct: 80})
	}
})
```

Save (Ctrl+S / ⌘S) and the project is rebuilt and restarted within a
second. Neither Home Assistant nor the add-on restarts. If your change doesn't
compile, the previous version keeps running.

## Where your projects are

In the add-on's config folder, `addon_configs/<id>_gohomeassistant/projects/`,
which you can reach with the Samba, SSH or Studio Code Server add-ons.
Projects are included in backups; build caches are not. Every project is a
git repository (see the *Changes* section and the *History* tab).

## Features

- `gohomeassistant.local/ent`: typed entities and services, generated from
  your instance (service parameters in `gohomeassistant.local/ent/p`). It is
  regenerated whenever entities or services change.
- Code completion, hover docs, auto-imports and gofmt on save (gopls).
- **Entities** panel: search, live state, insert as code.
- **Debug** tab: breakpoints, stepping, variables (Delve).
- **Logs** tab: output of all projects, kept on disk. Filter by level, search,
  load older entries; a line marks what is new since your last visit.
- **Traces** tab: every handler run with its trigger, log lines, service
  calls and errors.

## Coding agents (MCP)

A coding agent such as Claude Code can work on your projects: create them, read and
write files, build and see the compiler errors, read logs and traces, and look up
entities and services. It complements an MCP server for Home Assistant itself (e.g.
ha-mcp), which controls devices but cannot see this add-on.

1. In the add-on's **Configuration** tab, under **Network**, enter a port
   for *MCP endpoint* (e.g. `8098`) and restart the add-on.
2. The **Log** tab shows the address, e.g.
   `http://<this host>:8098/mcp/3f6c…`. Replace `<this host>` with the
   address of your Home Assistant.
3. Add it to the agent, for Claude Code:

   ```sh
   claude mcp add --transport http gohomeassistant http://homeassistant.local:8098/mcp/3f6c…
   ```

The long random part of the address is the password: whoever knows it can
change your automations, so treat it like one. It is sent unencrypted, so
use it in your home network only. To get a new one, delete
`mcp_secret` in the add-on's data and restart; to turn the endpoint off,
clear the port.

## Notes

- The add-on requests the `SYS_PTRACE` capability for the debugger.
- The first start and the first build of a project take a bit longer,
  because Go caches are filled.
