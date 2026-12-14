// extract.mjs — copy the browser session Cookie header for
// https://apigw.sberdisk.ru/ from the dedicated persistent browser profile
// to stdout, for piping into: sberdisk-session store
//
//   node scripts/browser-login/extract.mjs | bin/sberdisk-session store
//
// The cookie value goes only to stdout (the pipe). Everything diagnosed
// here (status codes, cookie names and lengths) goes to stderr. Nothing
// secret is printed, logged or written to disk by this script.
//
// Env: SBERDISK_BROWSER_PROFILE (default ~/.local/share/sberdisk-bridge-browser)
//      SBERDISK_CHROMIUM (executable override),
//      SBERDISK_BROWSER_TIMEOUT_MS (login wait budget, default 600000)
//      SBERDISK_BROWSER_HEADLESS=1 (headless; default headed so a human can
//      complete login/MFA in the window if the profile is not signed in)
import { chromium } from "playwright-core";
import { existsSync, readdirSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

const profileDir = process.env.SBERDISK_BROWSER_PROFILE || join(homedir(), ".local/share/sberdisk-bridge-browser");
const timeoutMs = Number(process.env.SBERDISK_BROWSER_TIMEOUT_MS || 600000);
const headless = process.env.SBERDISK_BROWSER_HEADLESS === "1";
const log = (...args) => console.error(...args);

function findChromium() {
  if (process.env.SBERDISK_CHROMIUM) return process.env.SBERDISK_CHROMIUM;
  const base = join(homedir(), "Library/Caches/ms-playwright");
  const candidates = readdirSync(base, { withFileTypes: true })
    .filter((e) => e.isDirectory() && e.name.startsWith("chromium-"))
    .map((e) => e.name)
    .sort();
  for (const dir of [...candidates].reverse()) {
    const exe = join(base, dir, "chrome-mac/Chromium.app/Contents/MacOS/Chromium");
    if (existsSync(exe)) return exe;
  }
  throw new Error("Chromium executable not found under " + base + " (set SBERDISK_CHROMIUM)");
}

async function profileStatus(page) {
  try {
    return await page.evaluate(async () => {
      const resp = await fetch("https://apigw.sberdisk.ru/profile", { credentials: "include" });
      return resp.status;
    });
  } catch {
    return 0; // wrong origin (still on the identity provider) — keep waiting
  }
}

const context = await chromium.launchPersistentContext(profileDir, {
  executablePath: findChromium(),
  headless,
});

try {
  const page = context.pages()[0] || (await context.newPage());
  await page.goto("https://files.sberdisk.ru/", { waitUntil: "domcontentloaded" });

  const deadline = Date.now() + timeoutMs;
  let status = 0;
  while (Date.now() < deadline) {
    status = await profileStatus(page);
    if (status === 200) break;
    if (!headless && (await page.evaluate(() => location.hostname)) === "files.sberdisk.ru") {
      log("waiting for sign-in in the browser window (profile status " + status + ")...");
    }
    await page.waitForTimeout(2000);
  }

  if (status !== 200) {
    log("not signed in (profile status " + status + "); aborting without saving anything");
    process.exit(1);
  }

  const cookies = await context.cookies("https://apigw.sberdisk.ru/");
  const header = cookies.map((c) => c.name + "=" + c.value).join("; ");

  log("cookies: " + cookies.map((c) => c.name + "(len " + c.value.length + ")").join(", "));
  process.stdout.write(header + "\n");
} finally {
  await context.close();
}
