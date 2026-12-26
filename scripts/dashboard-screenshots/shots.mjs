// Takes the dashboard screenshots in docs/images/dashboard from a server
// started by main.go. Run it through run.sh.
//
// Usage: node shots.mjs <base url> <admin token file> <sample config> <out dir>
import { chromium } from "playwright";
import { readFileSync } from "node:fs";

const [base, tokenFile, configFile, out] = process.argv.slice(2);
const token = readFileSync(tokenFile, "utf8").trim();
const sample = readFileSync(configFile, "utf8");

const browser = await chromium.launch();
const errors = [];

async function session(colorScheme) {
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 760 }, colorScheme });
  const page = await ctx.newPage();
  page.on("console", (m) => { if (m.type() === "error") errors.push(`${colorScheme}: ${m.text()}`); });
  return { ctx, page };
}

async function shot(page, name, idle = true) {
  if (idle) {
    await page.waitForLoadState("networkidle");
  }
  await page.evaluate(() => document.fonts.ready);
  await page.screenshot({ path: `${out}/${name}.png`, fullPage: true });
}

const light = await session("light");
let p = light.page;
await p.goto(`${base}/signin`);
await shot(p, "signin");
await p.fill("#token", token);
await Promise.all([p.waitForNavigation(), p.click("button[type=submit].btn-primary")]);
await p.goto(`${base}/`);
await shot(p, "overview");
await p.goto(`${base}/runners`);
await shot(p, "runners");
await p.goto(`${base}/runners/r-e6c713`);
await shot(p, "runner");
await p.goto(`${base}/runners/r-7f3a2c/logs`);
await p.click("[data-follow]");
await p.waitForSelector("[data-follow-status]:not([hidden])");
await p.waitForTimeout(500);
// The follow stream stays open, so the page never goes idle.
await shot(p, "logs", false);
await p.click("[data-follow-stop]");
await p.goto(`${base}/pools`);
await shot(p, "pools");
await p.goto(`${base}/jobs?since=7d`);
await shot(p, "jobs");
await p.goto(`${base}/usage`);
await shot(p, "usage");
await p.goto(`${base}/tokens`);
await shot(p, "tokens");
await p.goto(`${base}/config`);
await p.fill("#config", sample);
await Promise.all([p.waitForNavigation(), p.click("form[action='/config'] button[type=submit]")]);
await p.evaluate(() => window.scrollTo(0, 0));
await p.screenshot({ path: `${out}/config.png` });

const dark = await session("dark");
p = dark.page;
await p.goto(`${base}/signin`);
await p.fill("#token", token);
await Promise.all([p.waitForNavigation(), p.click("button[type=submit].btn-primary")]);
await p.goto(`${base}/`);
await shot(p, "overview-dark");

await browser.close();
console.log(errors.length ? errors.join("\n") : "no console errors");
