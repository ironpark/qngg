// Webpack 3 configuration used by scripts/fetch-web-tooling.sh. It mirrors the
// upstream web-tooling-benchmark webpack.config.js "cli" target (same fs/module
// aliases, raw-loader virtual file system) but, instead of
// the Benchmark.js-driven src/cli.js, emits one standalone script per workload
// (dist/<name>.js) whose entry is the unmodified upstream
// src/<name>-benchmark.js. Each script defines the global
// `var WebToolingBenchmark = {name, fn}`, so a host can time one fn() call per
// iteration without Benchmark.js (which needs timers and calibrates its own
// iteration counts). A single all-workloads bundle would be ~32 MB, which is
// needlessly expensive for engines that compile the whole script up front.
const path = require("path");
const webpack = require("webpack");
const targetList = require("./src/cli-flags-helper").targetList;

const entry = {};
for (const name of targetList) {
  entry[name] = `./${name}-benchmark.js`;
}

module.exports = {
  context: path.resolve("src"),
  entry,
  output: {
    filename: "[name].js",
    path: path.resolve("dist"),
    library: "WebToolingBenchmark",
    libraryTarget: "var"
  },
  bail: true,
  resolve: {
    alias: {
      fs: require.resolve("./src/vfs"),
      module: require.resolve("./src/mocks/dummy")
    }
  },
  plugins: [
    new webpack.BannerPlugin({
      banner:
        "// Web Tooling Benchmark (https://github.com/v8/web-tooling-benchmark)\n" +
        "// bundled for qngg/benchmarks by scripts/fetch-web-tooling.sh.\n" +
        "// See benchmarks/webtooling/THIRD_PARTY_NOTICES.md for licenses.\n" +
        "var global = this;\n" +
        "if (typeof console === 'undefined') {\n" +
        "  console = {log: function() {}};\n" +
        "}",
      raw: true
    }),
    new webpack.DefinePlugin({
      ONLY: JSON.stringify(undefined)
    })
  ]
};
