# Third-Party Notices: Web Tooling Benchmark Bundles

The workload bundles that `scripts/fetch-web-tooling.sh` builds into
`benchmarks/webtooling/dist/` (not committed) contain third-party code under
the licenses below. The build also copies the license files shipped with each
bundled npm package into `dist/licenses/<package>@<version>/` and the upstream
license into `dist/LICENSE.web-tooling-benchmark`.

## Web Tooling Benchmark

[v8/web-tooling-benchmark](https://github.com/v8/web-tooling-benchmark) at
commit `4a12828c6a1eed02a70c011bd080445dd319a05f` (v0.5.3 plus its final
dependency update), Copyright 2017 the V8 project authors, BSD-3-Clause: see
[LICENSE](LICENSE). That file also lists the licenses of the input payloads the
workloads process (Backbone.js, the CoffeeScript lexer, jQuery, Lodash,
MooTools, Preact, Redux, source-map, TodoMVC, Underscore.js and Vue.js: all
MIT except source-map, which is BSD-3-Clause). The remaining payloads are
`angular-material-1.1.8.css` (MIT), `bootstrap-4.0.0.css` (MIT),
`foundation-6.4.2.css` (MIT) and `todomvc/typescript-angular.ts`
(Apache-2.0).

[build/webpack.config.js](build/webpack.config.js) is derived from the
upstream `webpack.config.js` (BSD-3-Clause).

## Bundled npm Packages

Every npm package that webpack bundles into at least one workload, as resolved
from the upstream `package-lock.json` (`indexof` 0.0.1 declares no license
field; its upstream repository, component/indexof, is MIT):

| Package | Version | License |
| --- | --- | --- |
| `@babel/code-frame` | 7.0.0-beta.49 | MIT |
| `@babel/core` | 7.0.0-beta.49 | MIT |
| `debug` | 3.1.0 | MIT |
| `source-map` | 0.5.7 | BSD-3-Clause |
| `@babel/generator` | 7.0.0-beta.49 | MIT |
| `jsesc` | 2.5.1 | MIT |
| `@babel/helper-function-name` | 7.0.0-beta.49 | MIT |
| `@babel/helper-get-function-arity` | 7.0.0-beta.49 | MIT |
| `@babel/helper-split-export-declaration` | 7.0.0-beta.49 | MIT |
| `@babel/helpers` | 7.0.0-beta.49 | MIT |
| `@babel/highlight` | 7.0.0-beta.49 | MIT |
| `@babel/parser` | 7.0.0-beta.49 | MIT |
| `@babel/standalone` | 7.0.0-beta.32 | MIT |
| `@babel/template` | 7.0.0-beta.49 | MIT |
| `@babel/traverse` | 7.0.0-beta.49 | MIT |
| `globals` | 11.5.0 | MIT |
| `@babel/types` | 7.0.0-beta.49 | MIT |
| `to-fast-properties` | 2.0.0 | MIT |
| `acorn` | 5.5.3 | MIT |
| `ansi-regex` | 2.1.1 | MIT |
| `ansi-styles` | 3.2.1 | MIT |
| `arr-diff` | 2.0.0 | MIT |
| `arr-flatten` | 1.1.0 | MIT |
| `array-unique` | 0.2.1 | MIT |
| `asn1.js` | 4.10.1 | MIT |
| `assert` | 1.4.1 | MIT |
| `assertion-error` | 1.1.0 | MIT |
| `ast-types` | 0.10.1 | MIT |
| `autoprefixer` | 8.2.0 | MIT |
| `babel-code-frame` | 6.26.0 | MIT |
| `ansi-styles` | 2.2.1 | MIT |
| `chalk` | 1.1.3 | MIT |
| `supports-color` | 2.0.0 | MIT |
| `babel-generator` | 6.26.1 | MIT |
| `babel-helper-evaluate-path` | 0.4.3 | MIT |
| `babel-helper-flip-expressions` | 0.4.3 | MIT |
| `babel-helper-is-void-0` | 0.4.3 | MIT |
| `babel-helper-mark-eval-scopes` | 0.4.3 | MIT |
| `babel-helper-remove-or-void` | 0.4.3 | MIT |
| `babel-helper-to-multiple-sequence-expressions` | 0.4.3 | MIT |
| `babel-messages` | 6.23.0 | MIT |
| `babel-minify` | 0.4.3 | MIT |
| `babel-plugin-minify-builtins` | 0.4.3 | MIT |
| `babel-plugin-minify-constant-folding` | 0.4.3 | MIT |
| `babel-plugin-minify-dead-code-elimination` | 0.4.3 | MIT |
| `babel-plugin-minify-flip-comparisons` | 0.4.3 | MIT |
| `babel-plugin-minify-guarded-expressions` | 0.4.3 | MIT |
| `babel-plugin-minify-infinity` | 0.4.3 | MIT |
| `babel-plugin-minify-mangle-names` | 0.4.3 | MIT |
| `babel-plugin-minify-numeric-literals` | 0.4.3 | MIT |
| `babel-plugin-minify-replace` | 0.4.3 | MIT |
| `babel-plugin-minify-simplify` | 0.4.3 | MIT |
| `babel-plugin-minify-type-constructors` | 0.4.3 | MIT |
| `babel-plugin-transform-inline-consecutive-adds` | 0.4.3 | MIT |
| `babel-plugin-transform-member-expression-literals` | 6.9.4 | MIT |
| `babel-plugin-transform-merge-sibling-variables` | 6.9.4 | MIT |
| `babel-plugin-transform-minify-booleans` | 6.9.4 | MIT |
| `babel-plugin-transform-property-literals` | 6.9.4 | MIT |
| `babel-plugin-transform-regexp-constructors` | 0.4.3 | MIT |
| `babel-plugin-transform-remove-console` | 6.9.4 | MIT |
| `babel-plugin-transform-remove-debugger` | 6.9.4 | MIT |
| `babel-plugin-transform-remove-undefined` | 0.4.3 | MIT |
| `babel-plugin-transform-simplify-comparison-operators` | 6.9.4 | MIT |
| `babel-plugin-transform-undefined-to-void` | 6.9.4 | MIT |
| `babel-preset-minify` | 0.4.3 | MIT |
| `babel-runtime` | 6.26.0 | MIT |
| `babel-template` | 6.26.0 | MIT |
| `babylon` | 6.18.0 | MIT |
| `babel-traverse` | 6.26.0 | MIT |
| `babel-types` | 6.26.0 | MIT |
| `babylon` | 7.0.0-beta.32 | MIT |
| `base64-js` | 1.3.0 | MIT |
| `bn.js` | 4.11.8 | MIT |
| `braces` | 1.8.5 | MIT |
| `brorand` | 1.1.0 | MIT |
| `browserify-aes` | 1.2.0 | MIT |
| `browserify-cipher` | 1.0.1 | MIT |
| `browserify-des` | 1.0.1 | MIT |
| `browserify-rsa` | 4.0.1 | MIT |
| `browserify-sign` | 4.0.4 | ISC |
| `browserslist` | 3.2.4 | MIT |
| `buble` | 0.19.3 | MIT |
| `buffer-xor` | 1.0.3 | MIT |
| `caniuse-lite` | 1.0.30000830 | CC-BY-4.0 |
| `chai` | 4.1.2 | MIT |
| `chalk` | 2.4.0 | MIT |
| `check-error` | 1.0.2 | MIT |
| `cipher-base` | 1.0.4 | MIT |
| `coffeescript` | 2.2.3 | MIT |
| `color-convert` | 1.9.1 | MIT |
| `color-name` | 1.1.3 | MIT |
| `console-browserify` | 1.1.0 | MIT |
| `constants-browserify` | 1.0.0 | MIT |
| `convert-source-map` | 1.5.1 | MIT |
| `core-js` | 2.5.5 | MIT |
| `core-util-is` | 1.0.2 | MIT |
| `create-ecdh` | 4.0.1 | MIT |
| `create-hash` | 1.2.0 | MIT |
| `create-hmac` | 1.1.7 | MIT |
| `crypto-browserify` | 3.12.0 | MIT |
| `d` | 1.0.0 | MIT |
| `date-now` | 0.1.4 | MIT |
| `debug` | 2.6.9 | MIT |
| `deep-eql` | 3.0.1 | MIT |
| `des.js` | 1.0.0 | MIT |
| `detect-indent` | 4.0.0 | MIT |
| `diffie-hellman` | 5.0.3 | MIT |
| `dot-prop` | 4.2.0 | MIT |
| `electron-to-chromium` | 1.3.42 | ISC |
| `elliptic` | 6.4.0 | MIT |
| `es5-ext` | 0.10.42 | ISC |
| `es6-iterator` | 2.0.3 | MIT |
| `es6-map` | 0.1.5 | MIT |
| `es6-symbol` | 3.1.1 | MIT |
| `es6-weak-map` | 2.0.2 | MIT |
| `escape-string-regexp` | 1.0.5 | MIT |
| `escope` | 3.6.0 | BSD-2-Clause |
| `espree` | 3.5.4 | BSD-2-Clause |
| `acorn-jsx` | 3.0.1 | MIT |
| `esprima` | 4.0.0 | BSD-2-Clause |
| `esrecurse` | 4.2.1 | BSD-2-Clause |
| `estraverse` | 4.2.0 | BSD-2-Clause |
| `esutils` | 2.0.2 | BSD |
| `event-emitter` | 0.3.5 | MIT |
| `events` | 1.1.1 | MIT |
| `evp_bytestokey` | 1.0.3 | MIT |
| `expand-brackets` | 0.1.5 | MIT |
| `expand-range` | 1.8.2 | MIT |
| `extglob` | 0.3.2 | MIT |
| `is-extglob` | 1.0.0 | MIT |
| `filename-regex` | 2.0.1 | MIT |
| `fill-range` | 2.2.3 | MIT |
| `repeat-string` | 1.6.1 | MIT |
| `for-in` | 1.0.2 | MIT |
| `for-own` | 0.1.5 | MIT |
| `get-func-name` | 2.0.0 | MIT |
| `glob-base` | 0.3.0 | MIT |
| `is-glob` | 2.0.1 | MIT |
| `glob-parent` | 2.0.0 | ISC |
| `globals` | 9.18.0 | MIT |
| `has-ansi` | 2.0.0 | MIT |
| `hash-base` | 3.0.4 | MIT |
| `hash.js` | 1.1.3 | MIT |
| `hmac-drbg` | 1.0.1 | MIT |
| `ieee754` | 1.1.11 | BSD-3-Clause |
| `indexes-of` | 1.0.1 | MIT |
| `indexof` | 0.0.1 | UNKNOWN |
| `inherits` | 2.0.3 | ISC |
| `invariant` | 2.2.4 | MIT |
| `is-buffer` | 1.1.6 | MIT |
| `is-dotfile` | 1.0.3 | MIT |
| `is-equal-shallow` | 0.1.3 | MIT |
| `is-extendable` | 0.1.1 | MIT |
| `is-finite` | 1.0.2 | MIT |
| `is-number` | 2.1.0 | MIT |
| `is-obj` | 1.0.1 | MIT |
| `is-posix-bracket` | 0.1.1 | MIT |
| `is-primitive` | 2.0.0 | MIT |
| `isobject` | 2.1.0 | MIT |
| `isarray` | 1.0.0 | MIT |
| `js-tokens` | 3.0.2 | MIT |
| `jsesc` | 1.3.0 | MIT |
| `jshint` | 2.9.7 | (MIT AND JSON) |
| `lodash` | 4.17.11 | MIT |
| `kind-of` | 3.2.2 | MIT |
| `lebab` | 2.7.7 | MIT |
| `lodash` | 4.17.5 | MIT |
| `lodash.isplainobject` | 4.0.6 | MIT |
| `lodash.some` | 4.6.0 | MIT |
| `magic-string` | 0.22.5 | MIT |
| `vlq` | 0.2.3 | MIT |
| `md5.js` | 1.3.4 | MIT |
| `micromatch` | 2.3.11 | MIT |
| `normalize-path` | 2.1.1 | MIT |
| `miller-rabin` | 4.0.1 | MIT |
| `minimalistic-assert` | 1.0.1 | ISC |
| `minimalistic-crypto-utils` | 1.0.1 | MIT |
| `ms` | 2.0.0 | MIT |
| `buffer` | 4.9.1 | MIT |
| `string_decoder` | 1.1.1 | MIT |
| `normalize-range` | 0.1.2 | MIT |
| `num2fraction` | 1.2.2 | MIT |
| `number-is-nan` | 1.0.1 | MIT |
| `object.omit` | 2.0.1 | MIT |
| `os-browserify` | 0.3.0 | MIT |
| `parse-asn1` | 5.1.1 | ISC |
| `parse-glob` | 3.0.4 | MIT |
| `path-browserify` | 0.0.0 | MIT |
| `pathval` | 1.1.0 | MIT |
| `pbkdf2` | 3.0.14 | MIT |
| `postcss` | 6.0.21 | MIT |
| `postcss-nested` | 3.0.0 | MIT |
| `postcss-selector-parser` | 3.1.1 | MIT |
| `postcss-value-parser` | 3.3.0 | MIT |
| `prepack` | 0.2.25 | BSD-3-Clause |
| `preserve` | 0.2.0 | MIT |
| `prettier` | 1.9.2 | MIT |
| `private` | 0.1.8 | MIT |
| `process` | 0.11.10 | MIT |
| `process-nextick-args` | 2.0.0 | MIT |
| `public-encrypt` | 4.0.2 | MIT |
| `randomatic` | 1.1.7 | MIT |
| `is-number` | 3.0.0 | MIT |
| `kind-of` | 4.0.0 | MIT |
| `randombytes` | 2.0.6 | MIT |
| `randomfill` | 1.0.4 | MIT |
| `recast` | 0.12.9 | MIT |
| `regex-cache` | 0.4.4 | MIT |
| `remove-trailing-separator` | 1.1.0 | ISC |
| `repeat-element` | 1.1.2 | MIT |
| `repeating` | 2.0.1 | MIT |
| `ripemd160` | 2.0.1 | MIT |
| `hash-base` | 2.0.2 | MIT |
| `safe-buffer` | 5.1.1 | MIT |
| `seedrandom` | 2.4.3 | MIT |
| `semver` | 5.5.0 | ISC |
| `setimmediate` | 1.0.5 | MIT |
| `sha.js` | 2.4.11 | (MIT AND BSD-3-Clause) |
| `source-map` | 0.6.1 | BSD-3-Clause |
| `source-map-support` | 0.4.18 | MIT |
| `stream-browserify` | 2.0.1 | MIT |
| `readable-stream` | 2.3.6 | MIT |
| `strip-ansi` | 3.0.1 | MIT |
| `supports-color` | 5.4.0 | MIT |
| `timers-browserify` | 2.0.10 | MIT |
| `to-fast-properties` | 1.0.3 | MIT |
| `trim-right` | 1.0.1 | MIT |
| `type-detect` | 4.0.8 | MIT |
| `typescript` | 3.3.1 | Apache-2.0 |
| `uniq` | 1.0.1 | MIT |
| `util` | 0.10.3 | MIT |
| `util-deprecate` | 1.0.2 | MIT |
| `inherits` | 2.0.1 | ISC |
| `virtualfs` | 2.1.0 | Apache-2.0 |
| `vm-browserify` | 0.0.4 | MIT |
| `webpack` | 3.11.0 | MIT |
