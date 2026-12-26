# Maps in item frames

A filled map with player markers can cause expensive player lookups while displayed. GoBDS rejects attempts to put one in a regular or glow frame. Players can still carry it, use it away from frames, and frame maps without markers. The proxy never edits a map, frame, save or inventory. Existing displays need separate handling.

## Detection

The saved item's `tag.map_display_players` arrives as `Stack.NBTData["map_display_players"]`. Only byte 1 on a nonempty `minecraft:filled_map` counts. Names, map UUIDs, item damage and lock state cannot distinguish the two map types.

The negotiated item registry identifies the held item. Each session remembers only the stack ID and map flags for 36 inventory slots, offhand and cursor. Backend inventory packets refresh the snapshot. Successful stack responses can move those flags by unique stack ID. Replacing the item registry clears the snapshot.

A known server flag for the same stack takes precedence over the click. A different positive stack ID on an authoritative server invalidates that match. Otherwise the guard can use the click's flag when server evidence is missing. Unknown items, tags and targets pass. This is a prevention measure for normal gameplay. The proxy does not own authoritative block state, and cannot guarantee enforcement for fabricated packets, unsynced changes, direct BDS connections, scripts or world edits.

Both inventory transactions and player auth input go through the same check. Movement, block actions and independent stack requests survive a rejected embedded click. A legacy request receives an error response. Explanatory chat is limited to once per two seconds per client.

## Checks before enabling a new proxy build

- Use a disposable world. Insert ordinary and locator maps into regular and glow frames, then check inventory and frame contents from both the player and server. Reconnect and recheck. Break a frame and pick the map back up.
- Test the existing claim and border rules. Try main hand, offhand, inventory moves, a normal block, an existing map rotation and a held click. Verify movement, inventory prediction and the feedback cooldown on a retail client.
- With the pinned Dragonfly registry, frame states with a map or photo already present have separate runtime IDs. Rotation of a *non-map* item and insertion into an empty frame can share the same ID. Switch away from the locator map to rotate such an item.
- Run `go test -race ./...` on Linux. The packet tests cover indexed and hashed runtime IDs. Repeat the native check on engine or registry changes.

The rule is active wherever this build runs, independent of claim settings. Start with one proxy and watch for incorrect denials or inventory desync before expanding. No manager configuration change is required. Reverting to the previous proxy build disables the rule for new sessions.
