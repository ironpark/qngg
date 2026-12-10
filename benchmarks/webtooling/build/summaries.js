// Runs every dist/<name>.js bundle once under Node.js in a bare vm context
// (no require/process/Buffer, like an engine shell) together with
// ../driver.js, and prints the first-run result summaries as JSON. Used by
// scripts/fetch-web-tooling.sh to check a fresh build against
// ../expected.json, and to regenerate that file.
//
// Usage: node summaries.js <dist dir> [driver.js]
"use strict";

const fs = require("fs");
const path = require("path");
const vm = require("vm");

const dist = process.argv[2];
const driverPath = process.argv[3] || path.join(__dirname, "..", "driver.js");
const driver = fs.readFileSync(driverPath, "utf8");

const out = {};
for (const file of fs.readdirSync(dist).filter(f => f.endsWith(".js")).sort()) {
  const name = path.basename(file, ".js");
  const ctx = vm.createContext({});
  vm.runInContext(
    'var __wtbExpected = "";\n' +
      fs.readFileSync(path.join(dist, file), "utf8") +
      "\n" +
      driver,
    ctx,
    { filename: file }
  );
  vm.runInContext("run()", ctx);
  out[name] = vm.runInContext("summary()", ctx);
  // Two more runs, then the driver's own tearDown() check (first-run summary
  // plus later-run consistency) against the first-run summary.
  vm.runInContext("run(); run(); __wtbExpected = summary(); tearDown()", ctx);
}
process.stdout.write(JSON.stringify(out, null, 2) + "\n");
