// from-state.mjs — read a Playwright storage-state JSON file (written by
// playwright-cli state-save into a 0600 temp file), build the Cookie header
// a browser would send to https://apigw.sberdisk.ru/, and write ONLY the
// header to stdout for piping into: sberdisk-session store
// Diagnostics (names/lengths) go to stderr. The caller must delete the
// state file immediately after this process exits.
import { readFileSync } from "node:fs";

const file = process.argv[2];
if (!file) { console.error("usage: from-state.mjs <state.json>"); process.exit(2); }

const state = JSON.parse(readFileSync(file, "utf8"));
const cookies = (state.cookies || []).filter((c) => {
  const domainOk = c.domain === "apigw.sberdisk.ru" || c.domain === ".sberdisk.ru" || c.domain === "sberdisk.ru";
  const pathOk = !c.path || "/".startsWith(c.path) || c.path === "/";
  return domainOk && pathOk;
});

if (cookies.length === 0) {
  console.error("no cookies for apigw.sberdisk.ru in state file");
  process.exit(1);
}

console.error("cookies: " + cookies.map((c) => c.name + "(len " + c.value.length + ")").join(", "));
process.stdout.write(cookies.map((c) => c.name + "=" + c.value).join("; ") + "\n");
