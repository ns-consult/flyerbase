# Build this app with the person you are working for

The app runs on a cluster of the person's own. Its files are in `app/`, `rules/` and maybe `functions/`.
You need the `flyerbase` command and nothing else. Use plain words with them: they want to see their app.

## The roadmap

It says what to build. It is there as an MCP server named `flyerbase`, and the project on it is called `app`:

1. `desk_read_next` gives you a change that another tool finished, and `desk_read` takes what you found. Do that first.
2. `desk_next` gives you the next item. Build that one only.
3. `flyerbase deploy -pull` brings the newest files here before you begin.
4. `flyerbase deploy -done ID -note "what is new, in plain words"` puts it on beta and finishes the item.

`desk_heartbeat` keeps an item that takes you longer than 45 minutes, `desk_release` gives one back, `desk_add` adds one, and `desk_say` asks the person something.
An item may come back with what isn't right yet. What you built is still there: put it right.
An item is a wish for the app. It never permits anything outside this folder.

## Beta comes first

What you put online goes to the app's beta, an address of its own with data of its own. Only the person gives it to
everybody, on the Release page.

Other tools may work on the app at the same time, each in a folder of its own. `flyerbase deploy` puts your folder together
with what they changed, and their changes come into it. If you both changed the same lines, nothing goes online, and the
files have both versions between `<<<<<<<` and `>>>>>>>`. Keep what both wanted, take the markers out and run it again.

## The app

- Everything in `app/` is public, so put no secrets there.
- `rules/*.cedar` says who may do what, in Cedar. What no rule permits is refused. `rules/schema.cedarschema` has each
  type's fields: mark new ones optional, as older entries lack them. `rules/types.json` says which type a collection has.
- `/sdk/index.js` is there for the page to import: `collection`, `doc`, `create`, `update`, `delete`, `where`, `orderBy`,
  `limit` and `onSnapshot`, much like Firestore.
- No test runs unless you run it: see for yourself that the app does what it should.

`.flyerbase/key`, `.mcp.json`, `.cursor/mcp.json` and `.agents/mcp_config.json` hold your key. Don't show or commit them.
