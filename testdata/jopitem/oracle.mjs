// oracle.mjs — the acceptance oracle for internal/serial/jopitem.go.
//
// It boots the REAL Joplin 3.6.2 client library (@joplin/lib, pinned under
// integration/node_modules) against an in-memory SQLite database so that the
// authentic schema is available, then runs the genuine
// BaseItem.unserialize(content) on every fixture in testdata/serialized/*.md.
// It prints, as JSON on stdout:
//
//   { "schema": { "<type_>": { "<column>": "INT|TEXT|NUMERIC" } },
//     "items":  { "<fixture>.md": <unserialize output object> } }
//
// The Go test (jopitem_test.go) shells out to this harness and asserts that
// serial.BuildJopItem reproduces every item byte-for-byte (after JSON number
// normalization), and that serial's transcribed field table matches "schema".
//
// If the client library cannot be resolved (e.g. `npm install` was never run),
// it prints a single line beginning with "SKIP:" and exits 0, so the Go test
// skips rather than fails — mirroring testdata/e2ee/conformance.mjs.
//
// Usage:  node testdata/jopitem/oracle.mjs

import { readFileSync, readdirSync, existsSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join, resolve } from 'node:path';
import { execSync } from 'node:child_process';
import { createRequire } from 'node:module';

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = join(here, '..', '..');

function findJoplinLib() {
	const candidates = [];
	if (process.env.NOPLIN_JOPLIN_LIB) candidates.push(process.env.NOPLIN_JOPLIN_LIB);
	candidates.push(join(repoRoot, 'integration', 'node_modules', '@joplin', 'lib'));
	// In a git worktree the node_modules live in the main checkout; resolve it
	// via the common git dir (which points at the primary repo's .git).
	try {
		const commonDir = execSync('git rev-parse --git-common-dir', { cwd: repoRoot })
			.toString().trim();
		const mainRepo = dirname(resolve(repoRoot, commonDir));
		candidates.push(join(mainRepo, 'integration', 'node_modules', '@joplin', 'lib'));
	} catch { /* not a git repo, ignore */ }
	for (const c of candidates) {
		if (existsSync(join(c, 'models', 'BaseItem.js'))) return c;
	}
	return null;
}

const libDir = findJoplinLib();
if (!libDir) {
	console.log('SKIP: @joplin/lib not found (run `cd integration && npm install`)');
	process.exit(0);
}

// createRequire anchored inside the located node_modules so that @joplin/lib's
// own dependencies (@joplin/utils, sqlite3, moment) resolve.
const nodeModules = resolve(libDir, '..', '..'); // .../integration/node_modules
const require = createRequire(join(nodeModules, 'anchor.js'));

const shim = require(join(libDir, 'shim')).default;
shim.setNodeSqlite(require('sqlite3'));
const Logger = require('@joplin/utils/Logger').default;
const JoplinDatabase = require(join(libDir, 'JoplinDatabase')).default;
const { DatabaseDriverNode } = require(join(libDir, 'database-driver-node'));
const BaseModel = require(join(libDir, 'BaseModel')).default;
const BaseItem = require(join(libDir, 'models', 'BaseItem')).default;

const TYPE_NAMES = [
	[1, 'notes', 'Note'],
	[2, 'folders', 'Folder'],
	[4, 'resources', 'Resource'],
	[5, 'tags', 'Tag'],
	[6, 'note_tags', 'NoteTag'],
	[9, 'master_keys', 'MasterKey'],
	[13, 'revisions', 'Revision'],
];

async function main() {
	const db = new JoplinDatabase(new DatabaseDriverNode());
	db.setLogger(new Logger());
	await db.open({ name: ':memory:' });
	BaseModel.setDb(db);

	// Register lightweight class refs. BaseItem holds all (un)serialize logic;
	// none of the seven sync types override it, so the only thing these stand-ins
	// must provide is tableName()/modelType() for schema lookups.
	for (const [type, table, cls] of TYPE_NAMES) {
		const C = class extends BaseItem {
			static tableName() { return table; }
			static modelType() { return type; }
		};
		BaseItem.loadClass(cls, C);
	}

	const KIND = { 1: 'INT', 2: 'TEXT', 3: 'NUMERIC' };
	const schema = {};
	for (const [type, table] of TYPE_NAMES) {
		const cols = {};
		for (const f of db.tableFields(table)) cols[f.name] = KIND[f.type] || String(f.type);
		schema[type] = cols;
	}

	const serializedDir = join(repoRoot, 'testdata', 'serialized');
	const items = {};
	for (const file of readdirSync(serializedDir).filter(f => f.endsWith('.md')).sort()) {
		const content = readFileSync(join(serializedDir, file), 'utf8');
		items[file] = await BaseItem.unserialize(content);
	}

	process.stdout.write(JSON.stringify({ schema, items }));
}

main().catch(e => { console.error('ORACLE ERROR:', e && e.stack ? e.stack : e); process.exit(2); });
