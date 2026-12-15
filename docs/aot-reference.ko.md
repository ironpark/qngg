# AOT 레퍼런스

[README](../README.ko.md#순수-go-2단계-aot-githubcomironparkqnggaot)의 개요에서 다루지 않는 `github.com/ironpark/qngg/aot` 패키지의 상세 레퍼런스입니다. 컴파일러 내부 구조는 [aot.md](aot.md)(영문)를 참고하세요. 예제는 README AOT 개요의 스크립트 `src`(`factorial`, `normalize`, `label`)와 런타임 `rt`를 사용합니다.

## 일반 JavaScript

`WithAOT`와 `EnableTierUp`은 뜨거운 함수를 MIR O0로 컴파일합니다. `Eval`과 그 파일·바이트코드·프로그램 변형은 적격 함수를 즉시 컴파일합니다. MIR O2는 인라인 캐시 피드백으로 뜨거운 함수를 특수화합니다. 특수화가 거절되면 O0 코드가 그대로 남습니다.

`qngg.WithMaxAOTTableSlots(n)`은 런타임별 동적 함수 테이블 슬롯 상한을 정합니다. 이 테이블은 즉시 AOT, tier-up, O2, RegExp JIT가 함께 씁니다.

- **기본값:** 옵션을 생략하거나 0을 넘기면 32,768슬롯까지 허용합니다. 테이블은 필요할 때 늘어납니다.
- **이전 상한 유지:** `16384`를 넘기면 됩니다.
- **값의 의미:** 양수는 정확한 상한이고, 음수는 런타임 생성을 실패시킵니다.
- **테이블이 차면:** 추가 함수는 인터프리터에 남을 수 있습니다. 이미 설치된 O0 코드는 O2 없이 계속 실행됩니다.
- **RegExp JIT:** 별도 상한이 있습니다(기본 512슬롯).

**v0.11에서 이전하기**
- 옵션 목록에서 `WithLegacyBaseline()`을 제거합니다.
- `TieredConfig`와 `EvalConfig` 리터럴에서 `LegacyBaseline`을 제거합니다.
- 컴파일러는 `QNGG_AOT_MIR`과 `QNGG_MIR_O2_ALL`을 무시합니다.
- O2 없이 O0만 쓰려면 `aot.WithAOT(aot.WithDisableSpeculate())`를 쓰거나, 두 설정 중 하나에 `DisableSpeculate: true`를 지정합니다.
- 자동 Tier 2는 이와 별개로 동작합니다.
- 첫 실행은 새 네이티브 코드 캐시 공간을 채웁니다.

**v0.12.0 이후 이름 변경:** 즉시 컴파일 API에서 삭제된 baseline 컴파일러의 이름을 뺐습니다. 이전 이름은 deprecated 별칭으로 남아 있습니다.

| 이전 이름 | 새 이름 |
| --- | --- |
| `EvalBaseline` | `Eval` |
| `EvalBaselineFile` | `EvalFile` |
| `EvalBaselineBytecode` | `EvalBytecode` |
| `EvalBaselineProgram` | `EvalProgram` |
| `BaselineConfig` | `EvalConfig` |
| `BaselineBinding` | `EvalBinding` |
| `BaselineStats` | `EvalStats` |
| `BaselineSkip` | `EvalSkip` |

## Go에서 컴파일된 함수 호출

- **인자와 결과**: `Func.Call`은 형식 매개변수마다 `Arg`를 하나씩 받습니다. 숫자는 `aot.Num(x)`, `Float64Array`는 `aot.Float64s(slice)`입니다. 반환값은 `Result`(`Float64()`, `Bool()`, `IsUndefined()`, `Kind()`)입니다. 인자 개수나 종류가 틀리면 `ErrSignatureMismatch`로 실패합니다. `aot.CompileBytecode`는 `Runtime.Compile`이 만든 바이트코드를 런타임 없이 컴파일합니다.
- **할당 없는 호출**: `CallFloat64`와 `CallBool`은 `float64` 인자를 그대로 받습니다. `ctx`가 취소될 수 없는 경우(`context.Background()` 등)나 모듈을 `aot.Config{DisableInterruption: true}`로 컴파일한 경우에는 할당하지 않습니다. `InstanceConfig.TrimAboveBytes`를 설정하면 선형 메모리를 쓰는 함수는 호출마다 작은 할당이 한 번 생깁니다.
- **슬라이스**: 슬라이스는 인스턴스 메모리로 복사됩니다. 메모리가 겹치는 슬라이스는 호출 안에서도 Go에서와 똑같이 별칭 관계를 유지합니다. 함수가 수정한 내용은 수정할 수 있는 매개변수에 대해서만, 호출이 성공했을 때만 슬라이스에 반영됩니다.

## 바인딩

`Load` 사용을 권장합니다. `Load`는 스크립트가 실행되기 *전에* `Math`, `Number`, TypedArray 생성자를 캡처합니다. 스크립트 자신이 컴파일된 함수가 의존하는 내장 객체를 교체하면, 해당 함수는 컴파일 단계에서 QuickJS에 남겨지거나 `Load`가 아무것도 바인딩하지 않고 `*BindError`를 반환합니다. 어느 경우든 그 함수들은 계속 QuickJS에서 실행됩니다. 스크립트를 직접 평가한다면 그 뒤에 `Module.Bind`를 호출하세요. `Bind`는 그 시점의 내장 객체를 그대로 신뢰합니다:

```go
mod, err := aot.Compile(rt, "kernels.js", src, aot.Config{})
if err != nil {
	return err
}
defer mod.Close()

v, err := rt.Eval(ctx, "kernels.js", src)
if err != nil {
	return err
}
v.Free()

binding, err := mod.Bind(rt)
if err != nil {
	return err
}
defer binding.Close()
```

런타임은 한 번에 `Binding` 하나만 가질 수 있습니다. 두 번째 `Bind`나 `Load`는 `ErrAlreadyBound`로 실패하며, `Load`는 스크립트를 실행하기 전에 이를 확인합니다. `Module` 하나는 여러 런타임이 함께 쓸 수 있으므로, `Pool`에서는 setup 함수에서 바인딩합니다:

```go
// base는 src를 평가해 둔 런타임입니다. Bind 전에 스냅샷을 찍으세요.
// 바인딩된 런타임은 Go 함수를 갖고 있어 스냅샷을 찍을 수 없습니다.
snap, err := base.Snapshot()
if err != nil {
	return err
}

pool, err := qngg.NewPool(8, qngg.Config{Snapshot: snap}, func(rt *qngg.Runtime) error {
	_, err := mod.Bind(rt) // 런타임마다 Binding 하나, 모두 mod를 공유
	return err
}, qngg.WithSnapshotReset()) // 리셋을 쓰면 매 Do 전에 setup(즉 Bind)이 다시 실행됨
if err != nil {
	return err
}
defer pool.Close()
```

이 setup 함수에서처럼 `Close` 없이 버려진 `Binding`은 런타임이 더 이상 래퍼를 참조하지 않게 되면 가비지 컬렉터가 해제합니다.

**바인딩이 이득인 경우**: 간단한 바인딩된 함수를 JavaScript에서 호출하면 약 520 ns가 들고, 같은 함수를 일반 QuickJS에서 호출하면 약 29 ns입니다(호출당 중앙값, `BenchmarkBindCallOverhead`). 이 하한은 QuickJS↔Go 호스트 경계 비용입니다. 아무 일도 하지 않는 `qngg.Function`만으로 약 293 ns가 들고, 컴파일된 함수를 Go에서 직접 호출하면 약 82 ns입니다. 그러므로 한 줄짜리 헬퍼가 아니라, 루프나 배열 커널처럼 호출당 대략 0.5~1 µs 이상 일하는 함수를 바인딩하세요. `BindConfig{TrustedBindings: true}`는 바인딩된 함수, `Math`, `Number`, TypedArray 내장 객체가 원래 것 그대로인지 확인하는 호출별 검사를 건너뜁니다(`Math`와 메서드 하나 기준 약 280 ns). 이는 바인딩이 열려 있는 동안 JavaScript가 이들을 교체하지 않는다는 호출자의 약속입니다. 인자 검사는 항상 수행됩니다.

투명성의 한계:
- **함수 정체성**: 설치된 래퍼는 다른 함수 객체입니다. `name`, `length`, `prototype` 객체, `new`, `instanceof`, `this`는 그대로 동작하지만, `toString()`과 그 밖의 자체 속성은 다릅니다.
- **설치 대상**: 스크립트 최상위 함수 선언만 설치됩니다. 전역 `const f = function/arrow`는 컴파일되며 다른 컴파일된 함수가 호출할 때 네이티브로 실행되지만, 전역 렉시컬 바인딩은 교체할 수 없으므로 설치되지 않습니다.
- **ES 모듈**: 모듈은 바인딩할 수 없습니다(`ErrESModuleBind`). `aot.Config{AsModule: true}`로 컴파일해 export된 함수를 Go에서 호출하세요.
- **중단**: 컨텍스트가 끝난 상태의 바인딩된 호출은 QuickJS 자체의 인터럽트 처리에 제어를 넘깁니다.

## 컴파일 대상

- **함수**: 스크립트 최상위 함수 선언, 전역 `const f = function/arrow` 바인딩, ES 모듈 함수(`aot.Config{AsModule: true}`)입니다. 모듈 함수는 export 이름으로 불리며, export되지 않은 함수는 내부 피호출 함수로 컴파일됩니다.
- **타입**: 매개변수는 숫자 또는 `Float64Array`(Go에서는 `[]float64`)이며, 사용하지 않는 매개변수는 어떤 값이든 받습니다. 결과는 숫자, 불리언, `undefined` 중 함수마다 한 종류입니다.
- **연산**: `%`와 `**`를 포함한 `number` 산술, 비트·시프트 연산, 비교, `let`/`const`/`var` 지역 변수, `if`/`switch`/반복문, 재귀와 상호 재귀, 꼬리 호출(상수 스택), 컴파일된 함수 간 호출을 지원합니다.
- **내장 객체**: `Math` 메서드 `abs`, `ceil`, `floor`, `round`, `trunc`, `sign`, `sqrt`, `fround`, `imul`, `clz32`, `min`/`max`(인자 수 무관), `sin`, `cos`, `tan`, `asin`, `acos`, `atan`, `atan2`, `exp`, `log`, `log2`, `log10`, `cbrt`, `pow`, 인자 두 개의 `hypot`을 지원합니다. 또한 `Math`·`Number` 상수, `Number.isNaN`/`isFinite`, 상수 숫자 값을 가진 전역 `const`를 지원합니다.
- **배열**: `Float64Array` 매개변수의 원소와 `length`, 그리고 `Int8`, `Uint8`, `Uint8Clamped`, `Int16`, `Uint16`, `Int32`, `Uint32`, `Float32`, `Float64` 배열을 `new T(length)`로 만든 지역 TypedArray를 지원합니다.
- **SIMD128 자동 벡터화**: 단위 보폭 원소별 TypedArray 루프(`f64x2`, `f32x4`, `i32x4`, `i16x8`, `i8x16`)와 결합법칙이 보장되는 정수 리덕션(`| 0`, `>>> 0`, `&`, `|`, `^`)은 런타임 경계·64비트 앨리어싱 가드와 스칼라 꼬리 루프를 갖춘 WebAssembly `v128` SIMD 명령으로 자동 컴파일되며, QuickJS-NG와 0-ULP 비트 일치 시맨틱을 유지합니다(부동소수점 리덕션은 결합법칙 오차를 막기 위해 스칼라로 유지).
- **컴파일되지 않는 것**: 문자열, 객체와 일반 배열, `this`와 `arguments`, 클로저와 중첩 함수, `try`/`catch`와 `throw`, `async` 함수와 제너레이터, 기본값·나머지·구조 분해 매개변수, 재할당 가능한 전역(`let`/`var`), 그리고 `eval`이나 `with`를 쓰는 파일의 모든 함수. 이런 함수를 호출하는 함수도 컴파일되지 않습니다.

## 컴파일된 함수와 SkipCode

`mod.Functions()`는 컴파일된 함수 목록(`FuncInfo`: 이름, 매개변수 종류와 각 배열 매개변수의 `Mutated` 여부, 반환 종류)을 반환합니다. `mod.Lookup(name)`은 그중 하나를 반환합니다. `mod.Skipped()`는 QuickJS에 남은 모든 함수를 `SkipCode`, 바이트코드 오프셋, 사람이 읽을 수 있는 설명과 함께 반환합니다:

```go
info, ok := mod.Lookup("normalize")
// ok, info.Params[0].Kind == aot.ParamFloat64Array, info.Params[0].Mutated, info.ReturnKind == aot.KindNumber

for _, s := range mod.Skipped() {
	fmt.Println(s.Name, s.Code, s.Detail) // label unsupported opcode ...
}
```

| `SkipCode` | 의미 |
| --- | --- |
| `SkipUnsupportedOpcode` | 지원 범위 밖의 기능(문자열, 객체, `this`, 클로저, `try` 등)을 사용합니다. `Detail`과 `PC`가 무엇이 어디에 있는지 알려 줍니다. |
| `SkipNotNormalFunc` | `async` 함수, 제너레이터, 파생 클래스 생성자입니다. |
| `SkipNonSimpleParams` | 기본값·나머지·구조 분해 매개변수가 있습니다. |
| `SkipClosureCapture` | 바깥 스코프의 변수를 캡처합니다. |
| `SkipDynamicBinding` | 정적으로 알 수 없는 전역(`let`/`var`, 재할당되거나 조건부로 초기화되는 바인딩, `Error` 같은 전역)을 읽거나, 여러 번 선언되었거나, `eval`/`with`를 쓰는 파일에 있습니다. |
| `SkipTypeConflict` | 한 변수나 인자에 두 가지 타입이 필요합니다(예: 숫자가 대입되기 전에 사용되는 `var`). |
| `SkipMixedReturn` | 경로마다 다른 종류의 값을 반환합니다(예: 숫자 또는 `undefined`). |
| `SkipCalleeSkipped` | 컴파일되지 않은 함수를 호출합니다. |
| `SkipIrreducibleCFG` | 환원 불가능한(irreducible) 제어 흐름이 있습니다. |
| `SkipTranscendentalStrict` | `Config.StrictTranscendentals` 설정에서 초월 `Math` 함수를 사용합니다. |
| `SkipTooLarge` | 한 함수의 매개변수나 지역 변수가 엔진 한도를 넘습니다. |

## 시맨틱

- **정확한 결과**: 컴파일된 코드는 QuickJS와 비트 단위로 같은 결과를 계산합니다. `NaN`, 무한대, `-0`, `%`, `**`, 정수 변환, `Math.round`, TypedArray 저장이 모두 해당합니다. 초월 함수(`Math.sin`, `exp`, `pow` 등)도 마찬가지인데, QuickJS-NG가 실행하는 것과 같은 libm 코드, 즉 `qjs.wasm`의 wasi-libc를 별도의 작은 WebAssembly 모듈로 컴파일해 컴파일된 코드가 직접 호출하기 때문입니다(호출당 수 ns). `Config.StrictTranscendentals`를 켜면 초월 함수를 쓰는 함수는 모두 QuickJS에 남습니다(`SkipTranscendentalStrict`). 결과는 어느 쪽이든 같습니다.
- **예외와 `undefined`**: 컴파일된 코드는 QuickJS가 예외를 던질 지점에서 멈춥니다. `new Float64Array(-1)`(`RangeError`)과 선언 전에 `let`을 읽는 경우(`ReferenceError`)가 그 예입니다. 범위를 벗어난 읽기가 관찰 가능한 `undefined`를 만드는 경우와 `NaN` 인덱스에서도 멈춥니다. 직접 호출은 이때 `Kind`가 `TrapRangeError`, `TrapUninitialized`, `TrapOutOfBounds`인 `*TrapError`로 실패합니다. 바인딩된 호출은 QuickJS가 처음부터 다시 실행하므로(`DeoptBailouts`로 집계) JavaScript는 QuickJS 자신의 예외, `undefined`, `NaN` 인덱스로 생기는 속성까지 QuickJS와 똑같은 동작을 봅니다. 숫자로 쓰이는 범위 밖 읽기는 `NaN`이 되고, 범위 밖이나 소수 인덱스에 대한 쓰기는 JavaScript와 마찬가지로 무시됩니다.
- **배열 반영**: 배열의 변경 내용은 전부 아니면 전무 방식으로, 함수가 수정할 수 있는 매개변수(`ParamInfo.Mutated`)에 대해서만 반영됩니다. 트랩, 실패, 중단된 호출은 아무것도 쓰지 않으며, 그래서 투명한 재실행이 안전합니다. 메모리를 공유하는 뷰(겹치는 Go 슬라이스, 한 버퍼 위의 `Float64Array`들)는 호출 안에서도 바깥과 똑같이 별칭 관계를 유지합니다.
- **리소스 한도**: 컴파일된 코드는 QuickJS의 한도가 아니라 자체 스택(`Config.MaxWasmStackBytes`)과 메모리(`InstanceConfig.MaxMemoryBytes`) 한도 아래에서 실행되며, 꼬리 호출은 상수 스택으로 실행합니다. 따라서 QuickJS라면 스택이나 메모리가 부족했을 호출을 컴파일된 코드가 끝낼 수도 있고, 그 반대일 수도 있습니다. 한도를 넘으면 직접 호출은 `TrapStackOverflow` 또는 `TrapMemoryLimit`으로 실패하고, 바인딩된 호출은 런타임의 한도 아래에서 QuickJS가 다시 실행합니다.

## 리소스, 중단, 동시성

- **메모리**: 각 `Instance`는 배열 인자와 호출이 할당하는 모든 것을 담는 선형 메모리를 소유합니다. `InstanceConfig.MaxMemoryBytes`가 이를 제한합니다. 기본값은 `aot.DefaultMaxMemoryBytes`(64 MiB), 최댓값은 `aot.MaxAllowedMemoryBytes`(2 GiB), 최솟값은 64 KiB입니다. `InstanceConfig.TrimAboveBytes`를 설정하면, 호출 후 메모리가 그보다 커진 인스턴스는 다음 호출 전에 다시 생성됩니다. `Func` 핸들은 계속 유효합니다. 바인딩에는 `aot.BindConfig{Instance: aot.InstanceConfig{...}}`로 두 값을 전달합니다.
- **스택**: `Config.MaxWasmStackBytes`는 컴파일된 코드의 스택을 제한합니다. 0이면 Wasmtime 기본값을 유지합니다.
- **중단**: 컴파일된 코드는 루프 헤더와 함수 진입점에서 Wasmtime epoch 인터럽션으로 호출의 `context.Context`를 확인합니다. 실행 중에 컨텍스트가 끝난 호출은 `qngg.ErrInterrupted`와 일치하고 컨텍스트의 원인을 감싼 에러로 실패합니다. 컨텍스트가 이미 끝난 호출은 시작되지 않으며, 그 에러는 원인을 감쌉니다. `aot.Config{DisableInterruption: true}`는 최고 처리량을 위해 이 검사 없이 컴파일하며, 이때 컨텍스트는 호출 전후에만 확인됩니다. `Instance`는 중단이나 트랩 뒤에도 계속 사용할 수 있습니다.
- **동시성**: `Module`은 불변이며 동시에 사용해도 안전하므로, 여러 고루틴이 함께 인스턴스를 만들거나 바인딩할 수 있습니다. `Instance`는 한 번에 호출 하나만 실행하므로(동시 호출은 `ErrConcurrentUse`로 실패) 고루틴마다 하나씩 만드세요. 인스턴스는 생성 비용이 작고 네이티브 코드를 공유합니다. `Binding`은 자신의 런타임에 속하며, 그 런타임을 사용하는 고루틴에서만 사용해야 합니다.
- **신뢰할 수 없는 바이트코드**: `CompileBytecode`는 신뢰할 수 없는 출처의 QuickJS-NG 바이트코드도 받습니다. 형식이 잘못되었거나, 손상되었거나, 너무 크거나, 버전이 다른 입력은 패닉 없이 `*BytecodeError`로 거부하며, 그런 입력이 생성 코드를 위험하게 만드는 일은 없습니다. `Config.Limits`(`CompileLimits`)는 디코딩과 컴파일에 드는 자원을 제한하며, 0인 필드는 안전한 기본값(바이트코드 16 MiB, 함수 65,535개, 명령어 1,000,000개 등)을 뜻합니다.

| 에러 | 의미 |
| --- | --- |
| `*TrapError` | 컴파일된 호출이 멈췄습니다. `Kind`는 `TrapRangeError`, `TrapUninitialized`, `TrapOutOfBounds`, `TrapMemoryLimit`, `TrapStackOverflow` 중 하나입니다. |
| `*BytecodeError` | 바이트코드가 `Offset` 위치에서 거부되었습니다. `ErrBytecodeMalformed`, `ErrBytecodeChecksum`, `ErrBytecodeVersion`, `ErrBytecodeLimit` 중 하나로 언랩됩니다. |
| `*BindError` | `Bind`나 `Load`가 거부했으며 아무것도 바인딩되지 않았습니다. `Name`은 컴파일된 코드의 가정과 다른 함수, 상수, 내장 객체입니다. |
| `*InternalError` | 컴파일러 불변식이 깨졌습니다. 버그이므로 제보해 주세요. |
| `ErrNotCompiled`, `ErrSignatureMismatch` | 그 이름의 컴파일된 함수가 없거나, 인자 또는 결과 타입이 호출과 맞지 않습니다. |
| `ErrConcurrentUse`, `ErrClosed` | `Instance`가 다른 호출을 실행 중이거나, 객체가 이미 닫혔습니다. |
| `ErrAlreadyBound`, `ErrESModuleBind` | 런타임에 이미 바인딩이 있거나, 바인딩할 수 없는 ES 모듈입니다. |

## 네이티브 코드 캐시

`Config.Cache`는 Wasmtime이 생성한 네이티브 코드를 저장해, 이후 프로세스가 Cranelift 컴파일을 건너뛰게 합니다:

```go
cache, err := aot.NewDirCache(filepath.Join(userCacheDir, "aot"), // 없으면 0700으로 생성
	aot.WithHMACKey(key), // 32바이트 이상의 비밀 난수, Unix 외 플랫폼에서는 필수
	aot.WithCacheErrorHandler(func(err error) { log.Print(err) }),
)
if err != nil {
	return err
}

mod, err := aot.Compile(rt, "kernels.js", src, aot.Config{Cache: cache})
// mod.CacheHit()는 네이티브 코드를 캐시에서 불러왔는지 알려 줍니다.
```

캐시에서 불러온 네이티브 코드는 코드 자체를 검증하지 않고 실행됩니다. 따라서 캐시는 공유 라이브러리 디렉터리와 같은 신뢰 경계입니다. 모든 아티팩트를 인증하지 않는 한, 덜 신뢰하는 주체가 쓸 수 있는 캐시는 절대 사용하지 마세요. `NewDirCache`는 다음을 확인합니다:
- **키와 봉투**: 각 아티팩트는 Wasm 바이너리, ABI 매니페스트, Wasmtime 버전, OS와 아키텍처, 엔진 설정에 대한 SHA-256 키로 저장되며, 파일의 봉투(envelope)에도 같은 키가 들어 있어야 합니다.
- **소유권과 권한(Unix)**: 디렉터리는 심볼릭 링크가 아닌 실제 디렉터리여야 하고, 유효 사용자 소유여야 하며, 그룹이나 다른 사용자가 쓸 수 없어야 합니다. 각 파일은 심볼릭 링크를 따라가지 않고 열며, 같은 규칙을 만족하는 일반 파일이어야 합니다. 이 검사는 모든 읽기와 쓰기 전에 수행됩니다.
- **HMAC**: `WithHMACKey`를 쓰면 모든 아티팩트를 HMAC-SHA256으로 인증하고, 유효한 태그가 없는 아티팩트는 캐시 미스로 처리합니다. 소유권을 확인할 수 없는 Unix 외 플랫폼에서는 키가 필수입니다(없으면 `NewDirCache`가 실패). 디렉터리를 공유하거나 네트워크 스토리지에 둘 때도 사용을 권장합니다.
- **ABI 검사**: 역직렬화한 모듈은 import와 export가 예상 레이아웃과 정확히 일치할 때만 사용합니다.
- **최선 노력(best effort)**: 캐시 문제로 컴파일이 실패하는 일은 없습니다. 거부되었거나, 손상되었거나, 읽을 수 없는 아티팩트는 캐시 미스로 처리하고 `WithCacheErrorHandler` 함수에 보고합니다. `NewDirCache` 자체는 잘못된 인자에서만 실패하고, 사용할 수 없는 디렉터리에서는 모든 조회가 미스가 되므로 에러 핸들러나 `Module.CacheHit()`를 확인하세요.

직접 만든 캐시는 같은 계약 아래에서 `aot.Cache` 인터페이스(`Get`/`Put`)를 구현하면 됩니다.
