// Lists the npm packages that webpack bundled into dist/*.js (from
// `webpack --json` stats) and copies each package's license file(s) into
// <out>/licenses/<package>/, so the locally built bundles always ship with
// their third-party license texts. Prints a Markdown table
// (package, version, license) to stdout.
//
// Usage: node licenses.js <web-tooling-benchmark checkout> <stats.json> <out dir>
"use strict";

const fs = require("fs");
const path = require("path");

const [root, statsPath, outDir] = process.argv.slice(2);
const stats = JSON.parse(fs.readFileSync(statsPath, "utf8"));

// "../node_modules/@babel/standalone/babel.js" -> "@babel/standalone"
// (including nested node_modules, keeping the innermost package).
const pkgDirs = new Set();
const visit = modules => {
  for (const m of modules || []) {
    if (m.modules) visit(m.modules);
    const id = (m.name || "").split("!").pop();
    const idx = id.lastIndexOf("node_modules/");
    if (idx < 0) continue;
    const rest = id.slice(idx + "node_modules/".length).split("/");
    const name = rest[0].startsWith("@") ? rest.slice(0, 2).join("/") : rest[0];
    const rel = id.slice(0, idx) + "node_modules/" + name;
    pkgDirs.add(path.resolve(root, "src", rel));
  }
};
visit(stats.modules);
for (const child of stats.children || []) visit(child.modules);

const rows = [];
for (const dir of [...pkgDirs].sort()) {
  const pkg = JSON.parse(fs.readFileSync(path.join(dir, "package.json"), "utf8"));
  let license = pkg.license || pkg.licenses || "UNKNOWN";
  if (typeof license === "object") {
    license = [].concat(license).map(l => l.type || l).join(" OR ");
  }
  const files = fs
    .readdirSync(dir)
    .filter(f => /^(licen[cs]e|copying|notice)/i.test(f));
  const dest = path.join(outDir, "licenses", pkg.name + "@" + pkg.version);
  fs.mkdirSync(dest, { recursive: true });
  for (const f of files) fs.copyFileSync(path.join(dir, f), path.join(dest, f));
  rows.push(`| \`${pkg.name}\` | ${pkg.version} | ${license} |`);
}
const uniq = [...new Set(rows)];
process.stdout.write(
  "| Package | Version | License |\n| --- | --- | --- |\n" + uniq.join("\n") + "\n"
);
