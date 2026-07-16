# Joplin item serialization format — behavior spec

Reverse-engineered from the Joplin desktop/mobile client library
(`packages/lib`), for a clean-room reimplementation ("Noplin Server"). All
line numbers refer to the sparse clone at
`joplin-client/packages/lib/...` used for this analysis. No source code is
reproduced verbatim below — algorithms are described in prose, and every
concrete byte sequence shown was constructed independently and verified by
round-tripping it through an independent re-implementation of the algorithm
described here (see `serialized/EXPECTED.json`).

Model type IDs (`BaseModel.ts:12-27`, enum `ModelType`):

| type_ | meaning |
|---|---|
| 1 | Note |
| 2 | Folder |
| 4 | Resource |
| 5 | Tag |
| 6 | NoteTag |

(3=Setting, 7=Search, 8=Alarm, 9=MasterKey, 10=ItemChange, 11=NoteResource,
12=ResourceLocalState, 13=Revision, 14=Migration, 15=SmartFilter — not
BaseItem sync types, not covered here.)

None of `Note`, `Folder`, `Resource`, `Tag`, `NoteTag` override `serialize`,
`unserialize`, or `fieldNames` — all serialization logic lives in
`models/BaseItem.ts`. `Note` overrides only `filter()` (`models/Note.ts:646-654`)
to pre-format the geolocation fields.

---

## 1. Overall layout

A serialized item is **at most three blocks**, joined by a blank line
(`"\n\n"`, i.e. two consecutive newline bytes) between adjacent present
blocks (`BaseItem.ts:491-497`):

```
[title]

[body]

key1: value1
key2: value2
...
```

- **Title block**: a single line, present whenever the item's table has a
  `title` column (notes, folders, resources, tags — NOT note_tags), *even if
  the title is the empty string*. Absence vs. empty-string matters: the
  block is included whenever `'title' in item` is true, regardless of value
  (`BaseItem.ts:464-466`, `493`).
- **Body block**: present **only if `output.body` is truthy**, i.e. only
  notes carry a body, and only when that body is a *non-empty* string
  (`BaseItem.ts:468-470`, `494`). An empty-string body is dropped entirely —
  no body block, no blank-line pair for it. The body itself may contain
  embedded blank lines and embedded colons (e.g. `"key: value"`-looking
  text) with zero escaping — see §5.
- **Props block**: one `key: value` line per serialized field, in field
  order (§3), always present (there is always at least `type_`).

Blocks are assembled as an array (`temp`) of whichever of
[title, body, propsBlockJoined] are present, then joined with `"\n\n"`
(`BaseItem.ts:491-497`). **There is no trailing newline** — `temp.join('\n\n')`
appends nothing after the last block. Verified: `services/synchronizer/ItemUploader.ts:53,70`
passes the string returned by `serializeForSync` directly as the PUT body
with no further modification, and all 8 fixtures in `serialized/` end with
`type_: N` and no `\n` byte (checked with `xxd`).

### Prop line format

Exactly `key`, then a colon, then a space, then the value:
`` `${key}: ${value}` `` (`BaseItem.ts:488`). On unserialize, the key is
everything before the **first** colon, trimmed; the value is everything
after that colon, trimmed (`BaseItem.ts:604-608`). This means:
- A value containing a colon is fine (only the first colon in the line
  splits it).
- A key can never legitimately contain a colon, but if a malformed line has
  no colon at all, unserialize throws (`Invalid property format: ...`,
  `BaseItem.ts:605`).
- Leading/trailing whitespace on either side of the colon is stripped in
  both directions (serialize doesn't add any beyond the one mandated space;
  unserialize trims defensively).

---

## 2. The unserialize algorithm (`BaseItem.unserialize`, `BaseItem.ts:587-643`)

In your own words, line by line:

1. Split the whole content string on `"\n"` into an array of lines
   (`content.split('\n')`, line 588). Trailing/embedded `\r` bytes are NOT
   stripped here (CRLF content would leave a `\r` glued to the end of each
   line, which then survives into whatever value it's part of — Joplin's
   escaping scheme, §5, is what's meant to prevent raw `\r`/`\n` from
   reaching this point inside prop *values*, but the title/body blocks and
   the raw split are `\r`-agnostic).
2. Walk the lines **backwards**, from the last line to the first
   (`for (let i = lines.length - 1; i >= 0; i--)`, line 593).
3. For each line, take a **trimmed** copy (`line.trim()`, line 596) only for
   the purpose of (a) checking if it's blank and (b) locating the colon —
   the untrimmed original lines are what get sliced into `body` below.
4. **If the trimmed line is empty**: this is the separator between the
   props block and everything above it. Set `body = lines.slice(0, i)`
   (all original, untrimmed lines strictly before this blank line) and
   **stop scanning** (`break`, lines 599-602). Because the scan runs
   backward, this finds the *last* blank line in the file — i.e. the one
   immediately above the props block — not the first one in the file. Any
   blank lines inside the body (e.g. paragraph breaks) are scanned over
   first and never trigger this branch, because a blank line only becomes
   a terminator if it's the **last** line encountered while walking
   backward that also produced no colon-split — in practice this works
   because the props block itself never contains blank lines, so the first
   blank line hit walking backward is guaranteed to be the title/body↔props
   separator.
5. **Otherwise**: find the first `:` in the trimmed line
   (`line.indexOf(':')`). If none exists, throw
   `Invalid property format: <line>: <content>` (line 605). Otherwise
   `key = line.substr(0, p).trim()`, `value = line.substr(p + 1).trim()`,
   and store `output[key] = value` (raw string, not yet unescaped or type
   -coerced) (lines 606-608).
6. If no `type_` prop was found (falsy, including missing or `"0"`), throw
   `Missing required property: type_: <content>` (line 611). Otherwise
   `output.type_ = Number(output.type_)` (line 612) — this is the *only*
   field the raw-parse loop itself converts to a non-string.
7. **Title extraction, if a props/body separator was ever found** (i.e.
   `body.length` is nonzero — for item types with no `title` field and no
   `body`, like NoteTag, no separator blank line ever exists in the file at
   all, so `body` stays `[]` and this whole step is skipped, leaving
   `output.title` unset/`undefined`): `body.splice(0, 2)` removes (and
   returns) up to the **first two** elements of the `body` array in place;
   `output.title = removed[0]` (lines 614-617). This assumes the
   serialized shape is always `[titleLine, blankLine, ...bodyLines]` —
   i.e. that if a title block exists it is followed by exactly one blank
   line before the body starts. Because `splice` tolerates arrays shorter
   than the requested count, this is safe even when there's no body at all
   (see §4 case B below) — it just removes whatever 1–2 elements exist.
8. `body` (now mutated, with the title line and its trailing blank line
   already spliced off) becomes the item's `body` field **only if
   `type_ === TYPE_NOTE (1)`**: `output.body = body.join('\n')` (line 619).
   For every other type, whatever is left in `body` after step 7 is
   silently discarded — non-note types never get a `body` property, even
   if stray lines happened to be there (shouldn't happen with
   correctly-serialized input, but it's the code's actual behavior).
9. `removeUnknownFields` (`BaseModel.ts:255-264`) drops any parsed key that
   isn't `type_` and isn't one of the target class's table columns
   (`hasField`, backed by `fieldNames()`). This is how e.g. a `body` prop
   *line* (which shouldn't exist as a literal `key: value` prop anyway,
   since body is a block not a prop) or any unrecognized/future field is
   silently dropped rather than erroring — forward compatibility.
10. **Validation** (lines 630-635, both throw `JoplinError` with code
    `malformedItem`):
    - If `id` is present and non-empty, it must match `/^[a-fA-F0-9]{32}$/`
      exactly (32 hex chars, case-insensitive) or the item is rejected.
    - If `file_extension` is present, it must NOT match `/[/\\]|\.\./` (no
      forward slash, no backslash, no `..`) — this exists specifically to
      stop a malicious/corrupt `file_extension` from escaping the resource
      directory when naively concatenated into a file path.
11. Finally, every remaining key in `output` is passed through
    `unserialize_format(type_, key, value)` (lines 637-640) — see §5 for
    the escaping/type-coercion rules that step applies.

### Note-vs-non-note differences, summarized

- Only `type_ === 1` (Note) ever gets an `output.body` assigned from the
  parsed content (line 619 gates on it explicitly). A Folder/Resource/Tag
  item that happens to have extra lines before its title (malformed input)
  would silently lose that content.
- Every type with a `title` DB column (notes, folders, resources, tags)
  gets `output.title` populated whenever the file contains at least one
  blank-line separator, title-or-not. NoteTag (no `title` column) never
  gets a title assigned, and `removeUnknownFields` would strip it out even
  if one were somehow parsed (it can't be — see next point).
- NoteTag serializes with **zero** blocks other than the props block (no
  title, no body — `'title' in item` is false because `note_tags` has no
  `title` column), so its file content is pure `key: value` lines with **no
  blank line anywhere**. On unserialize, the backward scan never finds an
  empty trimmed line, so it runs to completion without ever calling
  `break`; `body` stays `[]`; the title-extraction step (§ step 7) is
  skipped entirely. See `serialized/note_tag.md`.

### Empty title / empty body, both directions

- **Serialize, title = `""`**: title block IS emitted (empty first line),
  because `'title' in item` is true regardless of value and
  `typeof '' === 'string'` (line 493). Content starts with the byte
  sequence `""` followed by `"\n\n"` — i.e. the file *literally begins with
  two newline bytes* if there's also no body-block-skipping quirk in play.
  See `serialized/note_no_title.md`, which begins with `\n\n`.
- **Serialize, body = `""`**: body block is OMITTED (falsy check at line
  494), even though `output.body` was technically set to `''` at line 469.
  So a note with a title and an empty body serializes as just
  `title\n\nprops` — two blocks, not three. See `serialized/note_empty_body.md`.
- **Unserialize, title = `""` reconstructed**: works correctly — the title
  line is an empty string in the `lines` array; `body.splice(0,2)` still
  picks it up as element 0, so `output.title === ''` round-trips exactly.
- **Unserialize, body = `""` reconstructed**: also correct despite the
  "skip empty body" serialize behavior above, *because* `type_ === 1` note
  round-trips as follows: after step 7 splices off `[titleLine]` (only 1
  element existed in `body` — there was no body, so no blank-line
  separator between title and props existed to also get spliced), the
  remaining `body` array is `[]`, and `[].join('\n') === ''` — exactly
  reconstructing the original empty-string body. This only works because
  `Array.prototype.splice` gracefully handles requesting 2 elements from a
  1-element array.

---

## 3. Field lists per type_ (serialization order)

`BaseItem.serialize(item, shownKeys)` defaults `shownKeys` to
`ItemClass.fieldNames()` with `'type_'` appended as the last element
(`BaseItem.ts:454-458`). `fieldNames()` (`BaseModel.ts:228-239`) returns
the underlying SQLite table's column names **in column order** — i.e. the
order columns were declared in `CREATE TABLE` / added via
`ALTER TABLE ... ADD COLUMN` over the schema's migration history (SQLite
preserves declaration order in `PRAGMA table_info`, which is what
`tableFieldNames`/`tableFields` ultimately read, `JoplinDatabase.ts:186-213,
324`). This means the prop order in a serialized file is a *historical
artifact* of migration order, not alphabetical or logical grouping — a
reimplementer must hardcode this exact order or diff against real Joplin
output, since there's no other rule that generates it.

Reconstructed (from `JoplinDatabase.ts`'s inline migration history, version
1 through 53 — `structureSql` at lines 11-123, then each
`if (targetVersion === N)` block) and confirmed against every fixture's
round-trip in `serialized/EXPECTED.json`:

**type_ 1 — Note** (32 columns + `type_` = 33 props; `models/Note.ts` adds
no fields of its own):
```
id, parent_id, title, body, created_time, updated_time, is_conflict,
latitude, longitude, altitude, author, source_url, is_todo, todo_due,
todo_completed, source, source_application, application_data, order,
user_created_time, user_updated_time, encryption_cipher_text,
encryption_applied, markup_language, is_shared, share_id,
conflict_original_id, master_key_id, user_data, deleted_time, is_locked,
extracted_resource_ids, type_
```
(`title`/`body` are pulled out into their own blocks, not prop lines —
`BaseItem.ts:477`.) Origin: v1 `structureSql:22-42`; `user_created_time`/
`user_updated_time` v5 (`JoplinDatabase.ts:462-463`); `encryption_*` v9
(`:500-501`); `markup_language` v24 (`:744`); `is_shared` v26 (`:761`);
`share_id` v36 (`:932`); `conflict_original_id` v39 (`:949`);
`master_key_id` v40 (`:954`); `user_data` v43 (migration `43.ts`);
`deleted_time` v46 (migration `46.ts`); `is_locked`/`extracted_resource_ids`
v50 (migration `50.ts`). The v30 `alterColumnQueries` rewrite
(`JoplinDatabase.ts:783-811`) only changes `order`'s SQL type from INT to
NUMERIC — it doesn't change column order (its explicit key list matches the
accumulated order exactly).

**type_ 2 — Folder** (15 columns + `type_` = 16 props):
```
id, title, created_time, updated_time, user_created_time, user_updated_time,
encryption_cipher_text, encryption_applied, parent_id, is_shared, share_id,
master_key_id, icon, user_data, deleted_time, type_
```
Origin: v1 (`structureSql:12-17`); `user_created_time`/`user_updated_time`
v5; `encryption_*` v9; `parent_id` v12 (`:556`, note: appended at the end,
not inserted near `title` — a common mistake); `is_shared` v26; `share_id`
v36; `master_key_id` v40; `icon` v41 (`:959`); `user_data` v43;
`deleted_time` v46.

**type_ 4 — Resource** (24 columns + `type_` = 25 props):
```
id, title, mime, filename, created_time, updated_time, user_created_time,
user_updated_time, file_extension, encryption_cipher_text,
encryption_applied, encryption_blob_encrypted, size, is_shared, share_id,
master_key_id, user_data, blob_updated_time, ocr_text, ocr_details,
ocr_status, ocr_error, ocr_driver_id, is_locked, type_
```
Origin: v1 (`structureSql:72-79`); `user_created_time`/`user_updated_time`
v5; `file_extension` v7 (`:476`); `encryption_cipher_text`/
`encryption_applied` v9; `encryption_blob_encrypted` v9 (`:506`, added
after the shared loop, so it lands right after `encryption_applied`);
**v14's `alterColumnQueries` rewrite drops `fetch_status`/`fetch_error`**
(added at v13, `:560-561`) because that data moved to the new
`resource_local_states` table (`:583-597`) — a column can disappear from
this ordering, not just append; `size` v20 (`:705`); `is_shared` v26;
`share_id` v36; `master_key_id` v40; `user_data` v43; `blob_updated_time`
v44 (migration `44.ts`); `ocr_text`/`ocr_details`/`ocr_status`/`ocr_error`
v45 (migration `45.ts`); `ocr_driver_id` v48 (migration `48.ts`);
`is_locked` v50.

**type_ 5 — Tag** (11 columns + `type_` = 12 props):
```
id, title, created_time, updated_time, user_created_time, user_updated_time,
encryption_cipher_text, encryption_applied, is_shared, parent_id, user_data,
type_
```
Origin: v1 (`structureSql:50-55`); `user_created_time`/`user_updated_time`
v5; `encryption_*` v9; `is_shared` v26; `parent_id` v31 (`:818`); `user_data`
v43.

**type_ 6 — NoteTag** (9 columns + `type_` = 10 props; no `title`, no
`body` — always props-only, no blank-line blocks at all):
```
id, note_id, tag_id, created_time, updated_time, user_created_time,
user_updated_time, encryption_cipher_text, encryption_applied, is_shared,
type_
```
Origin: v1 (`structureSql:60-66`); `user_created_time`/`user_updated_time`
v5; `encryption_*` v9; `is_shared` v26 (the v26 loop includes `note_tags`).
Note `user_data` is **not** added to `note_tags` (migration 43 only touches
`notes`, `tags`, `folders`, `resources`).

`type_` is always emitted **last** — it's the only field appended after
`fieldNames()` returns, both for the default `shownKeys` in `serialize()`
and structurally in every fixture.

**No field is ever "skipped when empty"** for a normal (non-reduced)
serialize call — every key in `shownKeys` always produces a `key: value`
line, even when the value formats to an empty string (e.g.
`encryption_cipher_text: ` with nothing after the space). "Skipping" only
happens for `title`/`body`, which are blocks, not props, and follow the
truthiness rules in §1. The one place fields really do "vanish" versus get
an empty value is `removeUnknownFields` on the *unserialize* side dropping
columns the target schema doesn't recognize.

---

## 4. Value encoding rules (`BaseItem.serialize_format`, `BaseItem.ts:402-422`;
reverse in `BaseItem.unserialize_format`, `BaseItem.ts:424-451`)

### Timestamp fields
Exactly these five prop names get special handling on both sides:
`created_time`, `updated_time`, `sync_time`, `user_updated_time`,
`user_created_time` (`sync_time` is a `BaseItem` concept, not itself a
column on notes/folders/resources/tags/note_tags, but the list is shared
code).

- **Serialize**: if the value is falsy (0, null, undefined, ''), the prop
  serializes to the **empty string** (not `"0"`, not a zero-date) — line
  404. Otherwise: `moment.unix(ms/1000).utc().format('YYYY-MM-DDTHH:mm:ss.SSS') + 'Z'`
  — i.e. exactly ISO-8601 UTC with millisecond precision and a literal
  trailing `Z`, e.g. `2023-11-14T22:13:20.000Z`. This is byte-identical to
  JavaScript's `new Date(ms).toISOString()`.
- **Unserialize**: if falsy/missing, the prop becomes the **string**
  `"0"` (not the number `0`!) — line 438. Otherwise
  `moment(value, 'YYYY-MM-DDTHH:mm:ss.SSSZ').format('x')`, and `moment`'s
  `'x'` format token returns **a string** of the millisecond Unix
  timestamp, not a JS number (e.g. `"1700003600000"`, with quotes, is what
  actually comes out of `BaseItem.unserialize()` for every timestamp
  field). This is a very easy thing to get wrong in a reimplementation:
  **timestamps stay as strings straight out of `unserialize()`** — they
  only become real numbers later, when the caller runs the result through
  `Model.filter()` (which does `parseInt` on any column whose SQL type is
  `INT`, `BaseModel.ts:744-747`). `models/BaseItem.test.ts`'s sibling test
  in `services/e2ee/EncryptionService.test.ts:300` explicitly chains
  `Note.filter(await Note.unserialize(serialized))` for this reason —
  never call `unserialize()` alone and assume you have typed numbers.
  Confirmed empirically: `EXPECTED.json`'s `props_after_unserialize_format`
  shows `"user_updated_time": "1700003500000"` as a JSON *string* for every
  fixture, while sibling INT fields like `is_conflict` come out as a JSON
  *number* `0` (because those go through `Database.formatValue`, not the
  timestamp branch — see next section).

### Non-timestamp, non-diff fields — `Database.formatValue` (`database.ts:272-278`)
Every other prop name funnels through `Database.formatValue(fieldType, value)`
during unserialize (`BaseItem.ts:440`), where `fieldType` is looked up from
the target table's schema (`ItemClass.fieldType(propName)`):
- `null`/`undefined` → stays `null`.
- SQL type `INT` (`TYPE_INT = 1`) → `Number(value)`.
- SQL type `TEXT` (`TYPE_TEXT = 2`) → left as-is (string).
- SQL type `NUMERIC` (`TYPE_NUMERIC = 3`) → `Number(value)`.

On the serialize side there's no equivalent per-type branch for these
fields — everything not a timestamp/diff/null just gets template-string
coerced, `` `${propValue}` `` (line 412), then run through the escaping
pass (§5). Booleans stored as JS `true`/`false` are pre-converted to `1`/`0`
by `Model.filter()` *before* `serialize_format` ever sees them
(`BaseModel.ts:739-742`, called from `BaseItem.serialize` line 460) — by
the time `serialize_format` runs, a boolean column's value is already the
number `1` or `0`.

### Geolocation fields (`latitude`, `longitude`, `altitude`) — special-cased twice
1. **Before** `serialize_format` even runs: `Note.filter()`
   (`models/Note.ts:646-654`) overwrites these three fields to
   fixed-decimal-place **strings**: `Number(value).toFixed(8)` for
   latitude/longitude, `Number(value).toFixed(4)` for altitude — and a
   falsy input is coerced to `0` first (`Number(!v ? 0 : v).toFixed(n)`).
   So `serialize_format` receives e.g. the string `"45.50170000"` and just
   passes it through its generic `` `${propValue}` `` branch unchanged.
2. **On unserialize**, `unserialize_format` special-cases these three names
   explicitly (bypassing `Database.formatValue` entirely, lines 433-435):
   `Number(propValue).toFixed(places)`, `places = 8` for lat/long, `4` for
   altitude. Net effect: these three fields are represented as
   **fixed-decimal strings**, not numbers, at every stage of the pipeline
   that this library controls — e.g. `latitude: 45.50170000` in the file,
   `"45.50170000"` (string) out of `unserialize()`.

### `title_diff` / `body_diff` (Revision-only, not used by the 5 types
covered here, but part of the shared `BaseItem` code, `lines 406-408,
430-432`)
- Serialize: falsy → `''`; else `JSON.stringify(value)`.
- Unserialize: falsy → `''`; else `JSON.parse(value)`.

### null / undefined values, generically
- Serialize: any prop value that is `null` or `undefined` (and isn't a
  timestamp or diff field) serializes to the **empty string** (line 410) —
  indistinguishable on the wire from an explicit empty string. There is no
  "field omitted" representation; a null prop still gets a `key: ` line.
- Unserialize: for `Database.formatValue`-routed fields, only an *actual
  parsed value* of `null`/`undefined` maps back to `null` (line 273 of
  `database.ts`) — but since every prop value coming out of the raw
  line-parse (§2 step 5) is always at minimum an empty string `''` (never
  JS `null`), this branch is effectively unreachable for values that came
  from a real serialized file; a bare `key: ` line unserializes to `''`,
  which then goes through `Number('')` → `0` for INT/NUMERIC fields, or
  stays `''` for TEXT fields. This is worth getting right: **`key: ` with
  nothing after it means `0`, not `null`, for integer/numeric columns.**

### Number formatting summary
| Field kind | Example | Wire value | `unserialize()` output type |
|---|---|---|---|
| INT column (bool-ish or plain) | `is_todo` | `1` | JS `number` |
| NUMERIC column (`order`) | `order` | `1700000000000` | JS `number` |
| latitude/longitude | — | `45.50170000` (8dp) | JS `string` |
| altitude | — | `10.0000` (4dp) | JS `string` |
| timestamp (5 names above) | `updated_time` | `2023-11-14T23:13:20.000Z` | JS `string` of ms (e.g. `"1700003600000"`) |
| TEXT column | `title`/`author`/… | raw (escaped) text | JS `string` |

### Escaping rules for prop values (NOT applied to `body`)
Applied by `serialize_format` to every prop **except** when `propName ===
'body'` — the check is explicit and happens after the value has already
been stringified (`BaseItem.ts:415`, `443`): `body` is only ever written as
its own block anyway (never as a `key: value` prop line, see §1), so this
exemption is really about defense-in-depth / code reuse, but it matters
if you're implementing `serializeAllProps`-style helpers that might route
`body` through the props path — don't escape it if so.

**Serialize direction — apply in this exact order** (`BaseItem.ts:417-421`):
1. Replace every literal two-character sequence `\` + `n` with the
   three-character sequence `\` + `\` + `n` (i.e. double any existing
   backslash that precedes a literal `n`).
2. Replace every literal two-character sequence `\` + `r` with `\` + `\` +
   `r` (same idea for `r`).
3. Replace every **real newline character** (`\n`, 0x0A) with the literal
   two-character sequence `\` + `n`.
4. Replace every **real carriage-return character** (`\r`, 0x0D) with the
   literal two-character sequence `\` + `r`.

Steps 1-2 (escaping *pre-existing* literal backslash-n/backslash-r text)
run **before** steps 3-4 (which introduce *new* backslash-n/backslash-r
text from real control characters) — this ordering is what prevents the
newly-introduced escape sequences from steps 3-4 being mistaken for
user content and getting double-escaped by steps 1-2 (which have already
run by that point).

**Unserialize direction — apply in this exact (different, not simply
reversed) order** (`BaseItem.ts:445-450`), and only if the value is a
string (numeric/null values from the type-coercion step above pass through
untouched):
1. Replace every literal `\` + `n` two-char sequence with a real newline
   character.
2. Replace every literal `\` + `r` two-char sequence with a real
   carriage-return character.
3. Replace every occurrence of a literal backslash character **immediately
   followed by a real newline character** with the literal two-character
   sequence `\` + `n`.
4. Replace every occurrence of a literal backslash character **immediately
   followed by a real carriage-return character** with the literal
   two-character sequence `\` + `r`.

Why steps 3-4 exist and are necessary: consider a title that was originally
the literal two characters `\n` (backslash, n — not a real newline).
Serializing it: step 1 above doubles the backslash → `\\n` (three chars:
backslash, backslash, n). Now unserializing that `\\n`: step 1 of
unserialize scans for the two-char pattern `\n` (backslash immediately
followed by `n`) and finds it at *the second and third characters* of
`\\n` (backslash #2, then `n`) — converting them to a real newline and
leaving the *first* backslash dangling immediately before that new real
newline, i.e. the buffer now reads "backslash, real-newline-char". Steps
3-4 exist specifically to mop this up, converting that leftover
"backslash directly followed by a real newline" back into the correct
final literal two characters `\n` (backslash, n) — reconstructing the
original title exactly. Get this 4-step cascade wrong (e.g. implement it
as a single global regex pass, or reverse the step order) and any text
containing a literal backslash next to `n`/`r` will corrupt round-trips.
This was verified by hand-tracing `serialize_format`/`unserialize_format`
composed together and is not exercised by any of the fixtures shipped here
(none of the fixture strings contain a literal backslash), but it's flagged
because it's the single easiest part of this format to implement
incorrectly.

---

## 5. Validation on unserialize (recap with exact regexes, `BaseItem.ts:587-643`)

| Condition | Check | On failure |
|---|---|---|
| Missing `type_` prop | falsy after raw-parse (line 611) | plain `Error`: `` `Missing required property: type_: ${content}` `` |
| Prop line has no colon | `line.indexOf(':') < 0` (line 605) | plain `Error`: `` `Invalid property format: ${line}: ${content}` `` |
| `id` present, non-empty, malformed | `!/^[a-fA-F0-9]{32}$/.test(output.id)` (line 630) | `JoplinError` code `malformedItem`, message `` `Invalid item ID format: ${JSON.stringify(output.id)}` `` |
| `file_extension` present, unsafe | `/[/\\]|\.\./.test(output.file_extension)` (line 633) | `JoplinError` code `malformedItem`, message `` `Invalid file extension: ${JSON.stringify(output.file_extension)}` `` |

Notes on ordering/scope:
- The `type_`-missing and no-colon checks happen **during** the raw-parse
  loop / immediately after it, before any field-level validation.
- The `id`/`file_extension` checks run **after** `removeUnknownFields`, so
  they only fire if the target item type actually has those columns (all
  five covered types have `id`; only Resource has `file_extension`).
- An `id` of exactly the empty string `''` is explicitly allowed through
  (the regex check is skipped when `output.id === ''`) — this matters for
  brand-new, not-yet-saved items being round-tripped through
  serialize/unserialize in some UI code paths.
- There is no length/format validation on any other field — a garbage
  `mime` or `title` round-trips as-is.
- `JoplinError` (vs. a plain `Error`) is what lets sync-loop callers
  specifically catch code `'malformedItem'` and log-and-skip the one bad
  item rather than aborting the whole sync batch — a reimplementation
  should preserve this distinction (structural/required-field errors vs.
  format-safety errors) if it wants equivalent failure isolation.

---

## 6. `serializeForSync` (`BaseItem.ts:515-570`) — the E2EE-reduced form

When encryption is enabled, supported for the item's class, and the item
is actually encryptable (`itemCanBeEncrypted`, not `encryption_applied`
already), `serializeForSync`:

1. Serializes the **full** item normally (all fields, §3) into `serialized`
   (line 521).
2. Encrypts that whole string via `encryptionService().encryptString(...)`
   → `cipherText` (lines 537-540).
3. Builds a **reduced** plain object containing only the intersection of
   the item's own properties with this fixed keep-list (line 558):
   ```
   id, note_id, tag_id, parent_id, share_id, updated_time, deleted_time,
   type_, is_locked, extracted_resource_ids
   ```
   (only keys the source item actually `hasOwnProperty`s are copied over —
   for a Note, that in practice means `id`, `parent_id`, `share_id`,
   `updated_time`, `deleted_time`, `type_`, `is_locked`,
   `extracted_resource_ids`; `note_id`/`tag_id` are NoteTag-only and
   wouldn't exist on a Note object.)
4. Adds `encryption_applied = 1` and `encryption_cipher_text = cipherText`
   to the reduced object (lines 567-568).
5. **Critically**, calls `ItemClass.serialize(reducedItem)` with **no
   second argument** (line 569) — meaning `shownKeys` is **not** the
   keep-list from step 3, it defaults (per `serialize`'s own logic,
   `BaseItem.ts:455-458`) to the item class's **full** `fieldNames()` list
   (all 32 note columns, in the §3 order) plus `type_`.

The consequence (verified in `serialized/note_e2ee.md` /
`EXPECTED.json`'s `"note_e2ee.md"` entry, and matching the assertion
`expect(!deserialized.title).toBe(true)` /
`expect(!deserialized.body).toBe(true)` in
`services/e2ee/EncryptionService.test.ts:308-309`):
- `title` is **never** in the reduced object (`'title' in item` is false),
  so **no title block is emitted at all** — not even an empty one. Same
  for `body`. This is the one case where a Note serializes with **zero**
  title/body blocks, just like NoteTag.
- Every one of the ~21 note fields that ISN'T in the keep-list (e.g.
  `created_time`, `is_conflict`, `latitude`, `author`, `is_todo`,
  `markup_language`, …) **still gets a `key: ` prop line emitted, with an
  empty value**, because `serialize_format(key, undefined)` hits the
  generic null/undefined branch and returns `''` (line 409-410). A naive
  reimplementer who assumes "only the keep-list fields are written" will
  produce a structurally different (shorter) file that a real Joplin
  client would still accept (unknown/extra-empty fields are harmless) but
  that won't match real server output byte-for-byte.
- `encryption_cipher_text` carries the real (opaque, base64-ish in
  practice) ciphertext string; `encryption_applied` is the string `"1"` on
  the wire (→ number `1` after `unserialize_format`).
- `updated_time` and `deleted_time` ARE present in the keep-list, so they
  serialize as real timestamp/int values, not blanked — these plus `id` /
  `parent_id` are exactly what the sync engine needs to route/diff the
  item without decrypting it.

This module does not implement encryption itself (no key material was
available in this environment); `serialized/note_e2ee.md`'s
`encryption_cipher_text` value is a fixed, clearly-fake placeholder string,
not real ciphertext — the point of the fixture is the **shape** of the
reduced serialization, not the crypto.

---

## 7. Fixture-by-fixture notes (`serialized/*.md`, `serialized/EXPECTED.json`)

All fixtures use fixed, hand-chosen deterministic IDs/timestamps so they're
reproducible; none of them were copied from any Joplin test file. Each was
generated by an independent re-implementation of the algorithm described
above and confirmed to round-trip (`unserialize(serialize(x))` reproduces
the intended field values) — see the `props_raw` (pre-`unserialize_format`)
vs. `props_after_unserialize_format` (post) keys in `EXPECTED.json` for
each file, plus top-level `title`/`body`/`type_`/`updated_time_ms`/
`byte_length`/`ends_with_trailing_newline`.

- `note_full.md` — title `"Project Plan"`, a 3-paragraph body (2 embedded
  blank lines) where the middle paragraph itself starts with what looks
  like a prop line (`"Here is a line that looks like a prop: value but..."`)
  to prove the body is never parsed for colons; every note field populated
  with a representative non-default value (geolocation, todo, source app,
  etc).
- `note_no_title.md` — title `""`, non-empty 2-line body. Demonstrates the
  file **starting with `\n\n`** (empty title block still present).
- `note_empty_body.md` — title present, body `""`. Demonstrates the body
  block being **dropped entirely** (file is just `title\n\nprops`).
- `folder.md`, `resource.md`, `tag.md` — full field lists per §3, all in
  the reconstructed column order.
- `note_tag.md` — no title/body blocks at all; file is pure props, no
  blank line anywhere.
- `note_e2ee.md` — the `serializeForSync` reduced shape per §6: no title,
  no body, only `id`/`parent_id`/`share_id`/`updated_time`/`deleted_time`/
  `type_`/`is_locked`/`extracted_resource_ids`/`encryption_applied`/
  `encryption_cipher_text` carry real values; every other note field is
  present as an empty-valued prop line.

None of the eight fixtures end with a trailing newline byte (confirmed via
`xxd`/`ends_with_trailing_newline: false` in `EXPECTED.json` for all of
them).
