// audit-imports.js — a permanent build gate for the failure that crashed the app in 0.24.1:
// a Svelte file that uses a component tag it never imports. The Svelte compiler does not fail
// on this; it compiles the tag to a bare global reference, the browser throws ReferenceError on
// render, and the page shows a grid without controls. The audit runs before every vite build and
// fails the build on the first kind of that bug, where it costs a second, not a lost evening.
//
// A tag passes when the root name resolves to something the file actually has: a named or
// namespace import, a local const/let/var/function/class declaration, a $props destructuring, or
// the file itself (Svelte 5 lets a component reference itself by name). Everything else that
// starts with a capital letter in markup is a missing import.

import { readdirSync, readFileSync } from "node:fs";
import { join, relative } from "node:path";

const srcDir = new URL("./src", import.meta.url).pathname;
const webRoot = new URL(".", import.meta.url).pathname;
const failures = [];

const walk = (dir) => {
  for (const ent of readdirSync(dir, { withFileTypes: true })) {
    const path = join(dir, ent.name);
    if (ent.isDirectory()) {
      walk(path);
    } else if (ent.name.endsWith(".svelte")) {
      check(path);
    }
  }
};

const check = (path) => {
  const text = readFileSync(path, "utf8");
  const bindings = new Set();
  // the file itself: Svelte 5 allows a component to render itself by name
  bindings.add(basename(path));

  let markup = "";
  let last = 0;
  // every <script> block contributes its imports and declarations; the rest is markup
  for (const m of text.matchAll(/<script[^>]*>([\s\S]*?)<\/script>/g)) {
    markup += text.slice(last, m.index);
    last = m.index + m[0].length;
    collectBindings(m[1], bindings);
  }
  markup += text.slice(last);

  for (const tag of markup.matchAll(/<([A-Z][\w$]*(?:\.[A-Z][\w$]*)?)/g)) {
    const root = tag[1].split(".")[0];
    if (!bindings.has(root)) {
      failures.push(
        `${relative(webRoot, path)}: <${tag[1]}> is used in markup but never imported or declared — ` +
          `Svelte compiles it to a bare global and the app crashes at render`,
      );
    }
  }
};

const basename = (path) => path.slice(path.lastIndexOf("/") + 1).replace(/\.svelte$/, "");

const collectBindings = (js, bindings) => {
  for (const imp of js.matchAll(/import\s+([^;]+);/g)) {
    const clause = imp[1];
    for (const named of clause.matchAll(/\{([^}]+)\}/g)) {
      // named imports, with or without "as": every binding after "as" is the local name
      for (const part of named[1].split(",")) {
        const id = part.split(/\s+as\s+/).pop().trim();
        if (/^[A-Za-z_$][\w$]*$/.test(id)) bindings.add(id);
      }
    }
    // default imports and bare imports ("import Foo from ...", "import * as Foo from ...")
    const head = clause.split(/\bfrom\b/)[0];
    for (const d of head.matchAll(/(?:^|,)\s*([A-Za-z_$][\w$]*)/g)) {
      bindings.add(d[1]);
    }
    const ns = clause.match(/\*\s+as\s+([A-Za-z_$][\w$]*)/);
    if (ns) bindings.add(ns[1]);
  }
  for (const d of js.matchAll(/\b(?:const|let|var|function|class)\s+([A-Z][\w$]*)/g)) {
    bindings.add(d[1]);
  }
  // props that arrive capitalized are renderable components too
  for (const d of js.matchAll(/\{\s*([A-Z][\w$]*)\s*\}\s*=\s*\$props\(/g)) {
    bindings.add(d[1]);
  }
};

walk(srcDir);

if (failures.length > 0) {
  for (const f of failures) {
    console.error("audit-imports: " + f);
  }
  console.error(`audit-imports: ${failures.length} component tag(s) without an import — refusing to build`);
  process.exit(1);
}
console.log("audit-imports: every component tag resolves to an import or a declaration");
