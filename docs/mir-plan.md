# MIR: baseline을 대체하는 최적화 IR — 설계와 단계별 이전 계획

- 상태: M0~M7b 구현 완료(브랜치, v0.12.0 대상). 아래 설계와 전환 기준은 단계별 기록이다.
- 기준 커밋: `f0453ec` (v0.9.0 + Tier 2 plain-Array 커널)
- 범위: 일반 함수는 MIR O0, 투기 재컴파일은 MIR O2를 쓴다. 자동 Tier 2 배열 커널은 MIR에서 `ir`로 하강한다.

## 진행 상황

| 단계 | 상태 | 커밋 / 비고 |
|---|---|---|
| M0 E2' baseline deopt stress + 재개 헬퍼 | 완료 (go) | `0d36caf`, `docs/research/mir-milestones.md` |
| M0 E3 상태·코드 크기 | 완료 | 같은 문서 |
| M0 E5/E6 빈도 측정 | 완료 | 같은 문서 (측정 브랜치는 병합 안 함) |
| M0 E1, E4, E6 속도비 | 완료: E1 상한 +4~5%로 중단 기준에 걸림 | `docs/research/mir-milestones.md` |
| 범위 결정 (2026-12-11) | 병행: baseline 빠른 개선을 먼저 넣고, MIR은 유지보수(emitter 통합, baseline 교체)를 주목표로 M4까지 계속. M4 성능 목표는 Octane geomean +4% 수준 | |
| baseline 빠른 개선 A (stale epoch, 항상 중단되는 인라인 본문) | 완료: 사이트별 epoch 셀 + 재검증, 인라인 slow path 7종. babylon −7.7%, source-map −6.0%, esprima −5.3%, DeltaBlue −5.3%, babel −4.7% | `7db8692` |
| baseline 빠른 개선 B (shape 검사 중복 제거, feedback 없는 loop versioning 금지) | shape 부분 완료: 단형 사이트 상수 shape/슬롯 + 블록 내 재검사 제거, Octane +3.7% (Richards +20.8%), Web Tooling +1.6%. loop versioning 변경은 한 번 호출되는 hot 루프가 20% 느려져 보류(브랜치 `worktree-agent-a4eb46dccce705174-loopprobe`) | `9c316af` |
| M0 E7 | M3에서 완료: 사이트별 packed spill + 함수당 공용 exit. IC 사이트마다 guard를 두면(M2c 이후 O0 기준) 모듈 +20%, Web Tooling Cranelift +24% | `docs/research/mir-milestones.md` E7 |
| M1 (rtabi, wasmmod 추출) | 완료 (바이트 동일, 지문 불변) | `acd9c1d` |
| M2a (mir 핵심 + builder) | 완료: 함수 99.4%, 명령어 94.4% 수용, IC 사이트와 frame state가 baseline과 일치 | `2473971`, 결정 사항은 `aot/internal/mir/doc.go` |
| M2b-1 (RC 삽입 + VerifyOwnership) | 완료: 전체 코퍼스 삽입/검증 통과, dup 81만·free 52만 (단순 dup-on-every-use 대비 dup 31%, free 26%) | `f13638d`, 결정 사항은 `aot/internal/mir/rc/doc.go`. 남은 과제(M5): dup 81만 중 약 53만은 helper가 fast path에서도 피연산자를 consume하는 규약 때문에 생긴다. O0 성능 동등성 작업에서 borrow 피연산자 변형 op로 줄인다 |
| M2b-2 (하강, out-of-SSA, 구조화, 방출, O0 연결) | 완료: `QNGG_AOT_MIR=o0`에서 parity/leak/fuzz/tier-up/WebTooling 전부 통과, 함수 98.5% MIR 컴파일. 성능은 baseline Tier 1(spec off) 대비 Octane 2.95배 느림(Crypto 35배: 정수 연산 inline fast path 없음), Wasm 크기 0.26배 | `25dc20d`, `aot/internal/mir/codegen/doc.go` |
| M2c (O0 inline fast path: 정수/실수 산술, 프로퍼티 IC, 배열, borrow 피연산자, 리터럴 IC, mapped arguments) | 완료(브랜치): baseline Tier 1(spec off) 대비 Octane geomean 1.26배, Web Tooling 0.98배, Wasm 0.51배. Crypto만 6.2배: 차이 전체가 baseline의 loop versioning(loopver를 끈 baseline 대비 1.00배)이라 M4c 몫. NavierStokes는 tier2가 대부분이라 비교 무의미. 남은 것: fast ABI, loop versioning, call 피연산자 borrow. dup 81만→62만, free 52만→65만 | `aot/internal/mir/codegen/doc.go`, `aot/internal/mir/opt` |
| M3 (MIR deopt exit, dispatch 훅 재개로 C 스택 절감, MIR deopt stress) | 완료: 압축 per-guard spill + 함수당 공유 exit(guard당 ~148 B, IC마다 guard 시 WT Cranelift +24% → O2는 guard 병합 필수), 호출자 `JS_CallInternal`에서 재개(전 프레임 재개 시 재귀 깊이 160 → 407), MIR stress 4 시드 85k–1.42M 재개 통과, (bytecode, pc) 사이트별 deopt 카운터. 미해결: inlined/Virtual/resume-after exit, guard 있는 함수의 mapped arguments, free 목록 경로 미검증 | `cbe473c` |
| M4a (O2: shape/poly/proto/gconst speculation, ValHint 언박싱, effect 기반 GVN, 미실행 사이트 pruning, 카운팅 deopt 후 무효화와 재컴파일 3회) | 완료(브랜치, `QNGG_AOT_MIR=o2`): Tier 1.5가 인라이닝/직접 호출/intrinsic을 쓰거나 baseline이 loop versioning하는 함수, 이득이 작은 함수는 Tier 1.5에 남김. Tier 1.5 대비 시간 geomean 0.991/0.994(16개 워크로드, 7라운드 두 번, 잡음 ±2~3%), Octane 전부 ±2% 안. O2가 맡는 함수가 적어서(Octane 22/228) 동등한 것이지 O2가 빨라서가 아니다. Web Tooling 바이트 +5~6%, Cranelift +17~24%(chai 2.5배). `QNGG_MIR_O2_ALL=1`로 O2가 모든 함수를 맡으면 geomean 1.247: Richards 1.8배, DeltaBlue 2.6배, Crypto 7.1배 느림(M4b/M4c 몫), Web Tooling은 0.92~1.08. 재컴파일 한도(3회)에 걸린 함수 0개. 남은 것: int32 표현 선택과 overflow deopt, 산술 CheckTag, 배열 speculation, 사이트별 deopt 한도 | `aot/internal/mir/opt/doc.go`, `aot/mir_o2*.go` |
| M4b (O2: 직접 호출, 단형 인라이닝, 다중 프레임 deopt, intrinsic, 재컴파일 3회 후 Tier 1.5 반환) | 완료(브랜치, mir-v5): step 0 분해에서 O2-all과 Tier 1.5의 차이는 호출 특수화였다(Richards는 fast ABI와 직접 호출, DeltaBlue는 인라이닝). `mir/opt/inline*.go`가 피호출자를 `mir/build`로 자체 feedback과 함께 만들어 그래프에 접합한다(함수 비트 + epoch cell 가드, 크기 120·깊이 제한, 항상 abort하는 본문 거부). deopt는 인라인 프레임을 C(`qjs_deopt_resume_inlined`)에서 안쪽부터 재구성하고, 꼬리 호출에 있는 인라인 호출자는 재개 없이 결과를 넘긴다. Math.sqrt/abs/floor/ceil/trunc/min/max와 `JS_CFUNC_f_f[_f]` intrinsic, 전역 객체 상수(`OpConstObj`)를 지원한다. 정책 모드는 O2가 intrinsic으로 만드는 호출만 맡는다. Tier 1.5가 인라인하거나 직접 호출하는 함수는 Tier 1.5에 남긴다: main과 교차 측정했을 때 이를 맡으면 Richards가 3~4% 느렸고 DeltaBlue는 빨라지지 않았다(O2 본문에 fast ABI가 없음). 그래서 호출 때문에 미루는 횟수는 M4a 규칙과 거의 같다(1,644 대 1,632회). Tier 1.5 대비 정책 geomean 0.991로 16개 모두 +1% 이내다(5라운드, 잡음 ±3~5%). `QNGG_MIR_O2_ALL=1`은 Tier 1.5가 더 인라인하는 함수를 Tier 1.5에 남기며 geomean 1.109이다: Richards 1.06~1.22(15/29), DeltaBlue 1.01~1.05(36/69), Crypto 4.7(M4c 몫). 모든 함수를 O2로 돌리면 Richards 1.37, DeltaBlue 2.20이다(main 1.79/2.59). `pendingO2`는 46에서 15로 줄었다(인라이닝 32→1, 정책 모드에서는 대개 Tier 1.5가 인라인해서 통과). 남은 것: O2 본문의 fast ABI 진입, 컴파일 함수 자신의 꼬리 호출 인라이닝, 인라인 본문 안의 호출/생성자/getlength/getelem, 다형 인라인 dispatch, 생성자 인라이닝, imul/push/pop/charCodeAt, chai 바이트(ALL 4.2배, main 4.8배) | `aot/internal/mir/opt/inline*.go`, `aot/mir_o2_inline*.go`, `aot/internal/mir/codegen/spec_call.go` |
| M4c (O2 loop versioning: int32/number 표현 선택, overflow·−0 exactness 검사, ToInt32, 배열 fast path와 `aot_num_elems`, LICM + guard hoisting, trip test 기반 BCE와 induction 변수 overflow 검사 hoisting, countdown fill pre-extend) | 완료(브랜치, mir-v6, `QNGG_MIR_O2_LOOPS=0`으로 끔): 가장 안쪽 루프마다 preheader의 entry 검사 → fast 버전 또는 원래 루프 복사본(generic). entry 실패는 generic 실행(deopt 없음), 루프 안 실패는 카운팅 deopt → 재컴파일 시 그 pc는 slow, 재컴파일 뒤 다시 deopt하는 element pc나 slow store가 있는 루프는 버전하지 않음. 루프별 feedback은 없다(verdict 항상 Unknown), TypedArray는 generic, 인라인 본문 state가 있는 루프는 버전하지 않음. 정책: baseline이 버전하는 루프가 있는 함수는 O2가 그 루프를 모두 버전하고 다른 이득(GVN 등)이 있을 때만 맡는다. 루프 버전만으로는 맡지 않는다(Tier 1.5도 같은 루프를 같은 속도로 버전함: Crypto am3를 루프 때문에 맡으면 1.06~1.15배). 그런 함수라도 같은 배치에서 Tier 1.5가 직접 호출하면 Tier 1.5에 남긴다(O2 본문에 fast ABI 진입이 없음). 그래서 정책에서 루프 때문에 미루는 횟수는 거의 그대로다(`versioned loop` 18 → 1 + `direct call target with a versioned loop` 15, 1라운드 시도 횟수), 정책에서 버전되는 루프는 8개. Tier 1.5 대비(7라운드 두 번, main 66b1629 기준) 정책 geomean 1.000/1.000(루프 끔 0.997/1.000), 16개 모두 ±3% 잡음 안, Crypto 1.015/0.989(루프 끔 0.991/0.996): 정책에서 루프의 이득은 측정되지 않는다. `QNGG_MIR_O2_ALL=1`은 1.029/1.020(루프 끔 1.101), Crypto 1.40/1.20(루프 끔 4.22; Crypto만 5라운드 1.19~1.28)로 목표 1.05는 미달이다. 분해: am3를 뺀 모든 함수를 O2로 돌리면 0.985, am3 하나만 O2면 1.33(5라운드 세 번: 0.985/0.932/0.982 대 1.33/1.24/1.28, 전부 O2 1.21/1.15/1.25). am3 마이크로는 호출당 반복 1000이면 1.00, 20이면 1.22이고 루프 없는 6인자 메서드 호출도 1.17이라 남은 차이는 루프 본문이 아니라 호출 경계로 보인다(추정: Tier 1.5 호출자 → O2 피호출자의 generic 호출, M4b의 fast ABI 진입 몫). `QNGG_MIR_O2_ALL_INLINES=1`(M4b의 "Tier 1.5가 더 인라인" 거부 끔)은 1.111, Crypto 1.61. M4b의 float64 OpBox가 정수도 double로 박싱해 Tier 1.5의 int fast path를 깨던 버그(Crypto bnpDRShiftTo의 `Math.max`, O2-all Crypto 4.5배의 원인)를 js_number 박싱으로 고쳤다. 바이트/Cranelift(Tier 1.5 → O2): 정책 chai 279K→481K/473K(72→151/155ms; 루프 끔 494K/486K, 161/162ms), source-map 473K→519K/540K(84→107/115ms; 루프 끔 521K/540K), uglify 2.00M→2.15M/2.14M(340→339/334ms; 루프 끔 2.14M/2.14M, 349/345ms). O2-all chai 1.41M/1.34M(406/386ms; 루프 끔 1.34M), source-map 499K(108ms; 루프 끔 496K), uglify 4.11M/3.96M(759/694ms; 루프 끔 4.18M). O2-all Crypto 무효화 9~10(루프 끔 5), 한도 걸린 함수 0. `pendingO2` 15→15(루프 단언 없음). Wasmtime이 거부한 모듈을 세고 테스트가 0을 단언한다(i32.load align 버그가 배치를 조용히 버리던 것을 잡음). 남은 것: 루프별 feedback, TypedArray 버전, 바깥 루프, 인라인 본문이 있는 루프의 복사, O2 fast ABI 진입(Crypto) | `aot/internal/mir/opt/doc.go` "Loops", `aot/internal/mir/opt/loop*.go`, `repr*.go`, `aot/mir_o2_loop*_test.go` |
| M4d (O2: 생성자 템플릿 할당, escape analysis와 scalar replacement, frame state의 가상 객체, 꼬리 호출 인라이닝, 인라인 본문의 throw → deopt) | 완료(브랜치, mir-v7, `QNGG_MIR_O2_ESCAPE=0`으로 끔): Tier 1.5의 생성자 템플릿(`SpecCtorTarget`, 위임 생성자 포함, 필드 8개 이하)을 자체 epoch cell(첫 실행에 `qjs_rt_ctor_revalidate`로 재검증)과 함께 `OpCtorOK` 가드 + `OpAllocObj`(C 할당, `qjs_rt_alloc_obj`)로 컴파일하고, 함수와 인라인 본문 모두에서 쓴다. `mir/opt/escape*.go`는 effect 모델 위에서 별칭(Assume/CheckTag, 다른 후보의 필드에 저장된 객체), 필드 load/store, shape 비교(접힘), 프로토 way(EpochOK는 `Virtual` 가드로 바꿔 `qjs_rt_spec_revalidate_virtual`), 상태 사용을 허용하고, 필드를 Braun식 on-demand SSA로 바꾼다. 상태가 이름하는 가상 객체는 `FrameState.Objects`(레이아웃, proto, 필드: 값/상수/다른 가상 객체)와 `SlotVirtual`로 기록하고, deopt 버퍼의 가상 섹션(`QJS_DEOPT_F_VIRTUAL`)을 `qjs_deopt_materialize`가 객체당 한 번 만들어(중첩은 나중에 패치) 모든 슬롯과 인라인 프레임에서 identity를 지킨다. Tier 1.5의 fused return/tail을 맞추려고 컴파일 함수 자신의 꼬리 호출도 인라인하고(var_ref가 없는 프레임만; C는 그 프레임을 재개하지 않고 안쪽 결과를 반환), 인라인 본문의 throw는 가장 이른 재개 가능 state에서 카운팅 deopt로 바꾼다(`opt.DeoptThrows`: 인터프리터가 인라인 프레임에서 던져 backtrace가 맞다). 정책: Tier 1.5가 생성자를 특수화하는 함수는 O2가 모두 할당하고 하나 이상 scalar-replace할 때만 맡는다. 테스트: escape `pendingO2` 12개를 O2(deopt 가드)에서 강제(pending 13→1, 남은 1개는 인라이닝). 합산 카운터로 o2/ALL 모두 통과하지만 O2 몫만 세면(`QNGG_TEST_O2_ESCAPE_ONLY=1`) ALL 8/12, 정책 2/12다(정책은 Tier 1.5가 인라인하는 함수를 Tier 1.5에 남김). 남은 4개(RayTrace Vector/Color, nested consumer 둘, 프로토 변경 3/4)는 인라인 한계: 인라인 본문 안의 호출(`normalize`→`magnitude`), getglobal IC(`new Flog.RayTracer.Vector`), 실행된 적 없는 IC 사이트가 있는 cold 경로. deopt stress(`TestMIRO2EscapeDeoptStress`, leak check)는 사례별 카운터를 요구한다: 중첩(물질화당 객체 3), 인라인 프레임, 두 슬롯·필드·인라인 this의 같은 객체(별칭으로 쓰고 다른 별칭으로 읽음), 참조 카운트 필드를 가진 객체가 살아 있을 때 인라인 callee의 throw(`mir_exception`), 프로토 setter, 그리고 가상 객체의 프로토를 버리고 메모리를 재사용시키는 호출(throw 포함: 프로토는 `OpConstObj`의 소유 참조로 state가 이름하는 동안 살아 있다). `TestMIRO2EscapeDeoptSweep`은 처음 60개 검사 각각에서 한 번씩 deopt한다. 함수당 가상 객체는 64개까지(`opt.MaxVirtualObjects`, C의 `QJS_DEOPT_MAX_VIRTUAL`). 변이: 필드 순서 뒤집기(`VIRT_REORDER`)는 결과가 달라지고, dup 생략(`VIRT_NODUP`)은 힙을 깨 자식 프로세스가 멈춘다(20초 deadline으로 검출). MIR O0 힙 236바이트 차이의 원인은 `rt->shape_hash` 확장 임계(2·(count+1) > size): 인터프리터는 catch 변수의 예외를 반환까지 살려 for-of 동안 해시 shape가 하나 많고 64→128 포인터로 커진다(`memory_used_size` 차이 정확히 256; 미리 shape 하나를 살리면 차이 0, 32개면 다음 배가에서 512). Tier 1.5 대비(5라운드 interleaved, 잡음 ±2~3%; escape 끔 비교는 같은 조건의 별도 실행 하나씩): 정책 geomean 0.998(16개 모두 ±2.6% 안, O2의 할당/가상 객체 0: 생성자가 있는 함수는 대개 인라인 때문에 Tier 1.5에 남음), ALL 1.024(M4c 1.029/1.020; Richards 1.062, DeltaBlue 1.019, RayTrace 1.012, Crypto 1.31은 M4c 몫, chai 1.058). ALL에서 escape를 끄면 RayTrace 0.986, Richards 1.057, DeltaBlue 1.017(측정 잡음 안에서 이득 없음): RayTrace는 할당 43곳 중 5곳만 가상화되고(나머지는 인라인되지 않은 호출로 escape), Richards와 DeltaBlue에는 O2가 템플릿으로 만드는 생성자가 없다. 바이트/Cranelift(Tier 1.5 → O2): 정책 chai 279K→499K(73→167ms), source-map 473K→521K(86→123ms), uglify 1.96M→2.15M(342→360ms); ALL RayTrace 379K→538K(escape 끔 442K; 54→68ms, 끔 50ms), chai 1.04M(314ms), uglify 3.91M(733ms). 남은 것: 객체 리터럴(`NewObject`) 할당 사이트(미구현: 지금 할당 사이트는 생성자 템플릿뿐), 정책 모드에서 O2가 생성자 함수를 거의 맡지 않는 것(측정한 워크로드에서 할당 0), 인라인 본문 안의 호출과 getglobal, 상속 생성자(`Parent.call(this)`) 템플릿, fused 리터럴, 할당 fast path(현재 C 호출) | `aot/internal/mir/opt/escape*.go`, `inline_throw.go`, `aot/internal/mir/codegen/alloc_obj.go`, `deopt_virtual.go`, `internal/qjswasm/aot_rt_escape.c`, `aot/mir_o2_escape*.go` |
| M4e (O2 fast-ABI 진입, fast cell, 직접 호출자 deferral 제거) | 완료(브랜치, mir-v7, `QNGG_MIR_O2_FAST=0`·`QNGG_MIR_O2_FAST_CELLS=0`으로 끔): 분리 측정(`TestMIRO2CallEntryMeasure`, 0~6인자·메서드·strict·자기 재귀)에서 Tier 1.5 → O2 호출은 1.44배로 Tier 1.5끼리 fast ABI 없이 부르는 1.47배와 같았다: 차이는 std ABI 진입(`$callN`, argv 복사, 즉시 프레임)이었다. O2 함수마다 baseline과 같은 param 배치(`(ctx, funcObj, this, args...)`, IC를 쓰고 인자 3개 이상이면 icData가 param 5)의 두 번째 진입을 만든다(`codegen/spec_call_fast.go`, `Input.Fast`): 프레임은 첫 helper 호출 전에 `$lazy_frame_enter`로 만들고 StackStep 예약 영역을 sf로 쓴다. leaf가 아니면 진입 시 interrupt poll과 스택 검사. deopt는 `QJS_DEOPT_F_FAST_ABI`로 helper 안에서 중첩 재개(argc = ArgCount, argv는 읽지 않음). sloppy `this`는 인라인 객체 검사. var ref·arguments·rest·생성자·클로저 생성이 있는 함수는 진입을 만들지 않는다. 배치 안의 Tier 1.5 호출자(`AltFast`)와 O2 호출자(`BatchCalls.DirectCall`)가 이 진입을 직접 부르고 자기 재귀도 그렇다. 재컴파일된 피호출자(Crypto am3는 O2-all에서 2~3번)는 generation cell이 빗나가 첫 배치의 호출자가 generic 호출로 떨어졌다: 직접 호출 대상인 O2 함수마다 fast cell(Go가 쓰는 epoch cell 두 워드: 살아 있는 export와 fast 진입의 table slot)을 두고, generation cell이 빗나가면 export slot이 `BC->aot_slot`일 때 table로 fast 진입을 부른다(O2와 Tier 1.5 호출자 모두). 분리 측정 geomean(5라운드, Tier 1.5 대비): O2 피호출자 1.44→1.10, O2 호출자 0.86, 둘 다 O2 0.97(분리 측정에서 sloppy `this`의 `PushThis`가 0.05~0.13을 차지해 인라인 검사로 바꿈). 정책: 직접 호출하는 함수를 Tier 1.5에 남기지 않는다(`QNGG_MIR_O2_DEFER_CALLS=old`로 복원). Tier 1.5가 인라인하는 함수는 계속 남긴다(그 deferral을 끄면 Richards 1.25, DeltaBlue 2.04, Crypto 1.40배: 인라이닝 몫). 루프를 버전하는 직접 호출 대상도 남긴다(진입이 있어도 Crypto 1.07~1.13배, am3 루프 본문 몫; `noloop`/`none`으로 끔). 호출 때문에 미룬 횟수(같은 트리에서 `old` 대 기본값, 1라운드, 루프 버전 직접 호출 대상 제외) 1,643 → 1,539(ALL 1,064 → 1,046). 교차 측정(7라운드, 16개): 정책 geomean 1.001(old 0.998, 5라운드에서는 1.006 대 1.003, 잡음 ±2~3%): 직접 호출자 deferral 제거는 속도 중립이고 목표(1.00 미만)에 못 미친다. O2-all 1.010(fast 진입 없이 1.025). Richards O2-all 0.99~1.00(진입 없이 1.05~1.07, 목표 달성), Crypto O2-all 1.13~1.21(진입 없이 1.25~1.36, 목표 1.05 미달). fast cell의 몫은 Crypto에서 잡음 안이다(7라운드 두 번: cell 1.13/1.21, cell 없이 1.24/1.17). Crypto에 남은 차이는 am3 본문이다: 프로파일에서 O2 am3 [fast ABI] self 64%(Tier 1.5 am3 약 57%), `$callN`은 hot path에서 사라짐. 재컴파일된 am3는 루프 안에서 `get_array_el`/`put_array_el`을 부른다(slow pc가 된 element 접근, M4c 몫). 바이트(1라운드, 실행마다 O2 함수 집합이 달라 chai·uglify는 효과보다 변동이 큼): ALL에서 fast 진입 없이/있게 source-map 500K/553~565K, Crypto 1.02M/1.13~1.15M, chai 1.28M/1.10~1.38M, uglify 4.41M/4.19~4.48M. Tier 1.5 대비 ALL은 chai 바이트 4.3~5.4배·Cranelift 4.5~5배, uglify 2.1~2.3배·2.1~2.5배, 정책은 chai 1.9배·2.0~2.4배, source-map 1.0~1.2배·1.4~1.9배, uglify 1.1배·1.0~1.1배. 남은 것: Tier 1.5가 인라인할 곳에서 fast-ABI O2 호출자의 인라이닝(인라인 deferral을 끄면 Richards 1.25, DeltaBlue 2.04, Crypto 1.40배), Crypto am3 루프 본문(O2-all 1.05 목표 미달), 피호출자 쪽 남은 10%(분리 측정 O2 피호출자 1.09~1.17), 다른 배치에서 나중에 컴파일된 Tier 1.5 호출자는 O2 피호출자 대신 baseline companion 복사본을 부름, 진입이 없는 함수(var ref·arguments·생성자), 다형 직접 호출의 fast cell, ALL 모드 source-map·uglify의 rc verify 오류 4건(ac230cd부터 있음) | `aot/internal/mir/codegen/spec_call_fast.go`, `aot/internal/baseline/alt_fast.go`, `aot/mir_o2_fastabi*.go` |
| M4 종합 (`96ad0e8`, mir-v8, 7라운드 interleaved, O2/Tier 1.5) | 정책 모드 geomean 1.001 (Crypto 1.057, Splay 1.027, 나머지 ±2%), O2-everywhere 1.013 (Crypto 1.20, chai 1.039, DeltaBlue 1.021, babylon 1.022). 참고: Tier 1.5/Tier 1 = 0.861. 크기(정책): chai bytes +69%/Cranelift +115%, source-map +20%/+40%; (everywhere) uglify 2.2배, chai 4.1배. 계획 게이트(+4%, suite −2% 이내) 미달: O2는 Tier 1.5와 동등까지 도달 | M4.5 데이터 |
| M4f (O2-everywhere 비용: 이득 기반 admission, 재컴파일 backoff·generic, 공유 deopt stub, 중복 guard exit 제거) | 완료(브랜치, mir-v9, `QNGG_MIR_O2_POLICY=old`로 이전 동작, 토큰 `noadmit`·`nobackoff`·`noprune`·`nogeneric`·`noremoved`·`remmin=N`·`remdiv=N`): d898c32 ALL 원인 분해(`TestMIRO2CostCauses`, 재컴파일 min-of-3, 로드 뒤 분석)에서 Web Tooling + RayTrace 합계 Tier 1.5 대비 bytes +28%, Cranelift +45%(uglify 2.1배, chai 4.4배)였고, O2 함수 단독 비용의 73%는 Tier 1.5가 맡지 않는 함수, 27%는 재컴파일(317회), exit는 bytes 4%·Cranelift 4%(RayTrace bytes 21%), fast 진입은 bytes 8%·Cranelift 2%였다. `aot/mir_o2_policy.go`: ALL 모드는 함수가 이득을 하나 이상 보일 때만 맡는다(인라인 호출, intrinsic, 직접 호출, 가상 객체, 버전된 루프, 언박싱 get 2개 이상, 전역 상수 2개 이상, GVN/shape 재사용으로 없앤 값이 max(2, 명령어/20) 이상). 거절된 함수는 Tier 1.5로 가지 않고 Tier 1에 남는다(나중의 O0). 같은 배치의 맡은 함수가 직접 호출하는 거절 함수는 맡는다. 재컴파일마다 speculation 예산을 2배씩(최대 64배) 다시 걸고, 재컴파일에서도 미실행 호출을 prune하며, deopt한 모든 pc의 프로퍼티 IC가 megamorphic이면 재컴파일하지 않고 generic으로 둔다(Tier 1). O2 준비는 함수·배치당 한 번(배치가 job을 버리고 다시 붙일 때 다시 최적화하던 것). `codegen/deopt_stub.go`: 함수에서 가장 흔한 deopt 카운트를 공유 exit로 옮기고(블록은 플래그만 세움), spill 코드가 바이트 단위로 같은 exit 2개 이상은 공유 exit 안의 stub 블록으로 `br`한다(RayTrace exit 143K→75K B, 936개 중 586개가 291 stub 공유). 피연산자 타입이 이미 검사 집합에 드는 CheckTag는 exit 없이 이동만 한다. 변이 검사: `MutateDeoptStubSlots`(stub에서 같은 종류 슬롯 두 개 교환)는 `TestMIRO2DeoptStubs`에서 결과를 바꾼다. fast 진입은 이미 배치 안 직접 호출 대상이나 fast cell(다른 배치 호출자)에만 있다: 160개 중 21개가 fast cell 전용이라 손대지 않음(`spec_call_fast.go`는 다른 작업 영역). 결과(ALL, Tier 1.5 → O2 bytes/Cranelift min-of-3): acorn 3.16M/262ms → 3.20M/319ms(+22%, 반복 측정 +22~26%: 목표선 위아래, 재컴파일 27회가 단독 비용의 25%), babylon 3.76M/375 → 3.88M/383(+2%), esprima −25%, espree −2%, source-map +15%, chai 256K/72ms → 152K/50ms(−30%), postcss −23%, uglify 1.98M/328 → 1.89M/297(−9%), RayTrace 379K/50 → 627K/71(+42%, Web Tooling 목표 밖), 합계 bytes −3%, Cranelift −6%(이전 +28%/+45%). O2 함수 1,203 → 320, 재컴파일 317 → 76, 무효화 320 → 109. 남은 단독 비용은 Tier 1.5가 맡지 않는 함수 55%, 재컴파일 15%, exit 1%, fast 진입 1%. 속도(7라운드 interleaved, 16개, O2/Tier 1.5 geomean): `old` 1.012 대 기본값(remdiv=20) 1.014(앞 실행 remdiv=50: 1.010 대 1.011), 잡음 ±2~3%. acorn은 1.02~1.03(old 1.00): 거절된 함수가 Tier 1.5 대신 Tier 1로 돈다. `old` 비교군도 새 exit 인코딩을 쓰므로 d898c32 그 자체는 아니다. backoff·재컴파일 prune·generic은 정책 모드(ALL 아님)에서도 켜지며 그 모드의 속도는 다시 재지 않았다. O2 everywhere에서 O2가 intrinsic을 갖지 않은 push/pop/charCodeAt/call 호출자는 Tier 1에 남아 해당 테스트 단언 셋을 `pendingO2(o2CallIntrinsics)`로 바꿨다. 남은 O2-all 로드의 약 617/937 함수는 여전히 기존 "tier 1.5 inlines more" deferral로 Tier 1.5가 컴파일한다(admission 자체는 Tier 1.5에 기대지 않음). 남은 것: acorn 재컴파일(27회, Cranelift 목표선), RayTrace(+42%, 무효화 19), push/pop/charCodeAt/call intrinsic(거절된 호출자), 정책 모드 속도 재측정, return_call 기반 함수 간 stub 공유(pc가 달라 함수 안 공유만 함) | `aot/mir_o2_policy*.go`, `aot/internal/mir/codegen/deopt_stub.go` |
| M4g (O2 인라이닝 격차: 다형 디스패치, 인라인 본문 연산, push/pop intrinsic) | 브랜치 `mir-o2-inline-gaps`, mir-v10(mir-v9는 다른 브랜치 a14896e가 씀). 측정 먼저: `TestMIRO2InlineGaps`(`QNGG_MIR_O2_INLINE_GAPS=1`)가 인라인 deferral을 끈 O2-all에서 Tier 1.5가 실제로 인라인하는 호출(`baseline.InlinedCalls`: Tier 1.5 컴파일과 같은 `prepareSpecInlinesWithABI` 경로, 후보가 아닌 실제 인라인)과 O2가 놓친 이유를 호출자·깊이별로 센다. 전(d898c32): DeltaBlue에서 Tier 1.5 인라인을 놓친 곳 d0 `may throw: callmethod` 22(push/pop), polymorphic 18, `ic site getlength` 10, getelem 9, d1 callmethod 6, 함수 34개를 Tier 1.5에 남김. Richards는 놓친 곳이 모두 후보(Tier 1.5도 인라인하지 않음)였다. 고친 것: (1) GVN이 숫자 연산 너머로 guard를 유지(`numericSafe`), 직접 호출 대상의 꼬리 호출을 untail(Richards TCB.run의 다형 꼬리 호출이 `$callN`으로 감). (2) 인라인 본문 연산(`opt.InlineBodyOps`): fast array의 length·element(guard 후 `ArrayLength`/`LoadElem`), 실행된 적 없는 property 사이트는 카운팅 deopt, `==`/`!=`는 둘 다 숫자이거나 둘 다 객체·nullish일 때 guard(identity 비교). (3) `Array.prototype.push`/`pop` intrinsic(`OpArrayPushOK`/`OpArrayPush`/`OpArrayPopOK`/`OpArrayPop`, `FHiddenWrites`, `$intr_arr_push_ok`/`$intr_arr_pop_ok`): OK op이 거짓이면 배열이 바뀌기 전에 deopt. (4) 다형 디스패치(`InlineCallee.Poly`, 2~4개): 함수 bits를 차례로 비교하고 arm마다 identity cell guard, 모든 arm을 만들 수 있을 때만. 컴파일하는 함수(깊이 0)에서는 어느 arm도 아닌 호출이 deopt 대신 generic 호출(Tier 1.5와 같음, 단형은 escape 때문에 deopt 유지). (5) 인라인 본문에서 deopt한 호출은 한 번 더 인라인하고(`againPCs`로 두 번째에 포기) 재컴파일 루프 없음. ALL 모드의 deferral 판단은 후보가 아니라 `InlinedCalls`와 비교. 후: Richards Tier 1.5가 더 인라인하는 함수 0, DeltaBlue 2(남은 T1.5 미스: Constraint.satisfy의 다형 arm ScaleConstraint.markInputs가 `.call` 호출을 담음 1곳). 인라인 사이트 DeltaBlue 47→193, Richards 19→21. 테스트: `o2InlineCases`에 array-ops·push-pop·polymorphic·equality(각각 인라인 본문 안 deopt + deopt stress 재실행), 변이 두 개(`TestMIRO2InlineMutations`: 다형 미스가 마지막 arm 실행, fast-array 검사 없는 length/element). `pendingO2` 인라이닝 waiver 1→0. 측정(5라운드 interleaved, O2/Tier 1.5). M4f 병합 전 트리(`QNGG_MIR_O2_ALL_INLINES=1`): d898c32 → 이 브랜치에서 Richards 1.095→1.016, DeltaBlue 2.125→1.014, geomean 1.110→1.034(Crypto 제외 1.070→1.009); 크기 DeltaBlue 558K→834K(Tier 1.5 524K), Cranelift 51→55ms(Tier 1.5 54ms), RayTrace 1.55M→1.64M. 7라운드 A/B에서 DeltaBlue는 1.02~1.04(경계선). 함수 하나씩 빼는 bisect(`QNGG_MIR_BISECT_DROP`, 잡음 ±2~3%)에서 Plan.execute(L1167)를 빼면 1.005: 가설은 루프 안 다형 미스 호출 때문에 LICM이 안 되는 것(확인 안 함). M4f(0676ab3) 위로 rebase한 뒤 병합 정책(admission, backoff)으로: geomean 1.042(Crypto 제외 1.017), Richards 0.985, DeltaBlue 1.092, RayTrace 1.101, 크기 DeltaBlue 611K/45ms, RayTrace 1.22M/154ms, chai 313K, uglify 1.76M. DeltaBlue와 RayTrace의 후퇴는 병합 정책 몫이다(같은 트리 5라운드: DeltaBlue 기본 1.16, `QNGG_MIR_O2_POLICY=old` 1.001, `noadmit` 1.014, `nobackoff,nogeneric` 1.014; RayTrace 기본 1.107, `old` 1.027, `noadmit` 1.036): admission이 거절한 함수는 Tier 1.5가 아니라 Tier 1로 돈다. ALL 모드의 "tier 1.5 inlines more" deferral은 유지(`QNGG_MIR_O2_ALL_INLINES=1`로 끔): rebase 전 16개 5라운드에서는 deferral 있음/없음 1.026/1.021이었지만, rebase 뒤에는 Tier 1.5가 더 인라인하는 함수를 admission이 거절하면 Tier 1 대신 Tier 1.5에 남기고, 병합 정책으로 있음/없음 1.047/1.062(RayTrace 1.020/1.151, Crypto 1.73/2.00, DeltaBlue 1.120/1.092, Richards 0.967/0.991, 나머지 ±2%): RayTrace가 deferral을 원한다(O2 함수 43 대 71, 무효화 24 대 51). 그래서 deferral 제거(과제 3)는 하지 않았다. Crypto는 쌍봉(같은 함수 집합에서 1.3~2.0)이고 push/pop을 끈 변형이 세 번 모두 10% 남짓 빨랐지만 Crypto의 O2 함수 어디에도 배열 intrinsic op이 없다(원인 미상). 재인라인은 Richards/DeltaBlue에서만 A/B했다(RayTrace 무효화 50→58, capped 6→9). 정책 모드의 deferral(`o2DeferInlines`)은 그대로이고 정책 모드는 측정하지 않았다. M4f가 pending으로 돌린 push/pop 호출자 단언은 다시 강제(admission이 intrinsic으로 받아들임). 남은 것: 인라인 본문 안의 호출(Tier 1.5는 허용, 후보 미스 중 가장 많음: DeltaBlue d1 callmethod 30, d0 14; lazy 인라인 프레임 필요), 생성자 인라이닝(construct 미스 DeltaBlue 17, Richards 10), interrupt poll이 있는 본문, 깊이 0 다형 미스 호출이 있는 루프의 LICM, fast-ABI 진입으로 들어온 O2 함수의 인라인 본문 안 deopt 전용 테스트(시도한 케이스는 deopt가 인라인 본문 밖에서 났다) | `aot/internal/mir/opt/inline*.go`, `aot/internal/mir/codegen/spec_call_intr.go`, `aot/mir_o2_inline*.go`, `aot/internal/baseline/inline_sites.go` |
| M4.5-loop (Crypto `am3` 루프 검사, O2-everywhere 소유권 검증 오류) | 완료(브랜치, mir-v11). **am3 원인**: (1) am3 마이크로벤치마크 n-sweep(직접 호출 제거)에서 O2가 모든 trip 수에서 +1.0~1.2 ns/iter(~35%), overflow 검사를 끄면 0.75배 → 차이 전부가 guard. WAT 비교: O2는 `xh*l`·`h*xl`에 i64 곱 overflow+−0 검사, `i++`/`j++`에 루프 안 overflow 검사(Tier 1.5는 −0만, 스텝 검사 없음). (2) Crypto의 숫자 배열은 Tier 1.5 루프가 언박싱한 f64를 정규화 없이 저장한(`emitLoopFastArrayStore`) float64 태그 정수라 첫 O2 컴파일의 엄격 태그 검사(pc 42, 86)가 deopt → 재컴파일이 pc 42를 number load로 바꿔 pc 53과의 GVN 병합이 깨지고 3번째 컴파일. **수정**: range 검사가 덮는 비-trip induction 변수의 스텝 검사 제거(`rangedSteps`, fast 배열 count < 2^29, 스텝 < 2^7), 범위상 정확한 곱은 −0만 검사(`OpI32MulZeroOK`, 한 인수가 음수가 아니면 한쪽만), 인수 하나가 루프 불변이면 entry에서(x>0 또는 x>=0, 실패 시 generic), deopt 난 배열의 산술용 원소 load는 −0 아닌 int32 값의 float64를 제자리에서 int32로 바꾸고 통과(`OpElemIsI32` Aux 1), 비트 연산만 쓰는 load는 number load. −0을 구분 못 하는 사용(비트 연산, 비교)만 있으면 검사를 빼는 안도 쟀지만(같은 이득) deopt 후 인터프리터가 0을 보고 pruned 호출 등에서 구분할 수 있어 불건전 → 버림. 마이크로: n=16/64/1000에서 Tier 1.5와 동등. **검증 오류 원인**: 인라인 본문의 frame state는 호출자 state(`Outer`)를 공유하는데 `promoteHeapBorrows`가 state 자신의 운반자만 보고 heap borrow(클로저 변수에서 읽은 피호출 함수) 창 밖 사용을 판단 → source-map(base64VLQ.encode가 toVLQSigned 인라인) 3개, uglify 1개. Outer 체인 전체를 운반자로 셈, 회귀 테스트 `TestMIRO2InlinedHeapCallee`. 16개 워크로드 검증 켜고 정책·ALL 모두 오류 0. **측정**: rebase 전(d898c32 위, crypto 15라운드×3, load avg ~17로 라운드별 ±20%): ALL 1.057/1.071/0.997(d898c32 1.20), 정책 0.996/0.996/0.982(1.057); 직접 호출 루프 deferral 제거(`noloop`)는 1.137/1.061/1.105라 유지. M4f·M4g 위(b7b01ae, mir-v11) 16개 7라운드: 정책 geomean 1.005(Crypto 1.026, 라운드 0.835~1.148; 나머지 0.98~1.04), ALL geomean 1.030(Crypto 1.407, 라운드 1.168~1.520; DeltaBlue 1.097, babylon 1.042, esprima 1.040, chai 1.032). Crypto ALL 동일 트리 A/B(7라운드×3, main 대비 head): main 1.505/1.532/2.171(라운드 1.28~2.84), head 2.108/1.722/1.857(1.41~3.00): 둘 다 불안정하고 차이 없음. 원인은 am3가 아니다: am3만 O2면 1.08(잡음), 함수 하나씩 O2로 켜면 bnpMultiplyTo 1.40, bnpSquareTo 1.16(나머지 ≤1.02). rebase 전에는 두 함수가 "all: tier 1.5 inlines more"로 Tier 1.5에 남았는데 M4f·M4g 뒤에는 "admission: inlined calls"로 O2가 맡고, 그 안의 `this.am(...)`은 `this`가 두 shape라 피호출자가 holder-slot load의 phi가 되어 일반 `callmethod`(Tier 1.5는 am3 직접 호출)로 컴파일된다(`o2Profitable`의 `coversCalls()`가 직접 호출 커버를 보지 않음). 타이밍 중 무효화는 라운드 2 이후 없음, 즉 라운드 간 흔들림은 재컴파일 churn이 아니라 정상 상태에서 생긴다. backoff·admission 끄기(`nobackoff`·`noadmit`·`old`)도 1.83/2.01/1.73. 남은 것: 그 admission/직접 호출 커버(M4f·M4g 영역), Tier 1.5의 f64 저장 미정규화(baseline 범위 밖, 고치면 am3 deopt가 사라짐을 확인) | 테스트: loop 케이스 digits·product-zero·second-iv·double-ints(o2 deopt stress 포함), 변이 `StepsUnranged`·`NoZeroCheck`, −0 원소 정규화 변이 수동 확인 |
| M4h (O2-everywhere admission: 놓친 이득과 비용) | 완료(브랜치, 코드 생성 변경 없음, MIR 버전 그대로; `QNGG_MIR_O2_POLICY=old`는 M4f 이전, M4g 기본값은 `companions,anydirect,nogenonce,calldiv=0,recsize=0`). **놓친 이득 조사**(`TestMIRO2AdmitBisect`: admission이 거절한 함수를 강제로 O2(`forced`)·Tier 1.5(`t15decl`)에 보내고, 포기한 함수를 Tier 1.5(`t15giveup`)에 보내 비교): 16개 워크로드 어디서도 거절된 함수를 O2나 Tier 1.5로 보내서 잡음 이상 빨라지지 않았다(DeltaBlue 15개 forced 1.087~1.094·t15decl 1.080~1.086 vs 기본 1.088~1.111; babylon은 같은 실행에서 old 1.145·기본 1.077·forced 1.039로 흔들려 미확정, `fullCharCodeAtPos`는 O2에 charCodeAt intrinsic이 없는 코드 생성 격차). DeltaBlue의 손실은 admission이 아니라 포기였다: L982 `Planner.incrementalAdd`, L1132 `Planner.addConstraintsConsumingTo`가 `c.satisfy`·`c.isSatisfied` megamorphic deopt로 재컴파일 0회에 generic 포기 → Tier 1에 남아 인라인을 잃음(t15giveup 1.007~1.010, nogeneric 1.004~1.017; `noadmit`가 고친 듯 보였던 것은 `o2GiveUp`의 Tier 1 보관이 `admit`에 걸려 있어서). RayTrace 격차는 재현 안 됨(유일한 포기는 L485 `Color.add` 3회 cap). **Crypto**(M4.5-loop의 `coversCalls` 가설과 다름): bnpMultiplyTo의 `x.am` 호출(call 61)은 `DirectCalls`에 있고 O2는 batch 직접 호출 2개를 만든다; 느린 것은 그 arm이 companion(Tier 1.5 fast-ABI 사본, am3)을 부르는 것: `specNoDirect` 0.95~1.08, companion arm만 건너뛰면 1.04~1.11, 기본 1.57~1.97(`QNGG_MIR_O2_FAST=0`·`FAST_CELLS=0`은 무효). 왜 companion am3가 설치된 am3보다 느린지는 미확인. **비용 회귀**: M4g 인라이닝 뒤 `coversCalls` 조기 분기로 들어오는 함수가 늘어 acorn O2 함수 65→~250, Cranelift +19%→+54~97%(acorn TSV: 117~140개가 "direct calls"로 admission, 재컴파일이 비용의 ~28%). **새 규칙**(`aot/mir_o2_policy.go`, 전부 ALL 모드만, 정책 모드는 그대로): (1) `genonce`: megamorphic deopt뿐인 첫 무효화는 그 사이트를 느린 경로로 두고 한 번 더 컴파일(`o2KeepUnstable`), 두 번째에 generic; (2) `nocompanions`: O2 코드의 batch 직접 호출은 batch 멤버만(`BatchCalls.AvoidCompanions`, 기본 off라 기본 코드 생성 불변), `memberdirect`: 직접 호출 이득도 멤버 대상만(`o2DirectCalls`, `attachO2`·`compileSync`가 `o2Input.members` 채움); (3) `calldiv=25`: 루프 없는 함수는 인라인·intrinsic·직접 호출 사이트가 max(1, insts/25)개 이상일 때만 그 이득으로 admission(`o2CallsWorth`, `coversCalls` 조기 분기에도 적용; 루프 있는 함수는 면제); (4) `recsize=50`: bytecode 50개 이상 함수는 재컴파일 1회 뒤 포기(`maxRecompiles`). 측정용 토큰 `t15decl`·`t15giveup`·`geninl`·`maxrec=N`·`force=L:L`·`decline=L:L`(`parseO2PolicyLines`). **ALL 측정**(rebase 뒤 b03da5e 위, 16개 7라운드 interleaved, load avg ~55~60, O2/Tier 1.5): old geomean 1.026(Crypto 제외 1.005, DeltaBlue 1.021, RayTrace 1.019, Crypto 1.400 라운드 1.08~1.50); M4g 기본 1.045(1.015, 1.111, 1.000, Crypto 1.607 1.32~1.89); 새 기본 1.012(1.008, 1.012, 0.996, Crypto 1.076 0.92~1.25), babylon 1.084(old 1.069, 잡음 범위 1.04~1.13). 측정 실행 모듈 합계 bytes old +27%·M4g +2%·새 −6%, Cranelift +53%·+14%·−0%. **비용**(`TestMIRO2PolicyCost`, WT+RayTrace, 모듈별 Cranelift min-of-3, T1.5 대비): Cranelift old +63%·M4g +27%·새 +9.9%, bytes +20%·−4%·−14%; 새 기본 워크로드별 Cranelift acorn +22.5%, babylon −1%, esprima −3%, espree +79%, source-map +9%, chai −36%, postcss +28%, uglify −25%, RayTrace +58%(old +61%). espree·postcss는 같은 정책 이전 로드에서 ±20% 안(load 60에서 T1.5 기준 166ms), acorn은 로드마다 +22~+54%로 흔들려 WT별 +25% 목표는 acorn·postcss·espree에서 확정 못 함. **프런티어**(NMG=nocompanions,memberdirect,genonce, ALL, Cranelift 합계는 실행마다 다름): NMG geomean 1.009·Cranelift +17%; NMG,calldiv=25 1.008·+9.5~12%(acorn +54~72%); +recsize=50 1.019(ab4, 잡음; ab5 11라운드 DeltaBlue 1.006·RayTrace 1.012·Crypto 1.065 0.84~1.15)·+2~10%(acorn +22~28%); +recsize=100 Cranelift +7%(acorn +51%); maxrec=1(모든 함수 재컴파일 1회) +3~9%지만 RayTrace 1.07로 탈락, maxrec=2 RayTrace 1.04. **정책 모드**(16개 7라운드): old 0.997(Crypto 제외 1.000, DeltaBlue 0.990, RayTrace 1.012, Crypto 0.952 0.90~1.28), 새 1.001(1.004, 1.001, 1.012, Crypto 0.952 0.92~1.10): 같음(새 규칙은 ALL 전용). 남은 것: companion 호출이 느린 원인(고치면 `nocompanions` 대신 companion을 쓸 수 있음, babylon·esprima가 `nocompanions`에서 ~2% 느려진 것도 여기일 수 있음), O2 charCodeAt intrinsic, acorn 비용(admission 'direct calls' 함수와 재컴파일), 낮은 load에서 비용 재측정 | 테스트: `TestMIRO2GenericOnce`·`GenericInlined`·`CallDiv`(루프 면제 포함)·`Companions`·`RecompileSize`·`PolicyAllOnly`; 측정 `TestMIRO2AdmitBisect`·`TestMIRO2PolicyCost`, `TestMIRO2PolicyMeasure` 라운드별 범위; `aot/mir_o2_policy*.go`, `aot/mir_o2_admit_bisect_test.go`, 훅 `aot/mir_o2.go`·`aot/mir_o2_inline.go`·`aot/speculate.go`·`aot/internal/baseline/batch_calls.go` |
| M4i (O2-everywhere companion·문자열·재컴파일 비용) | 완료(브랜치, `mir-v13`). **Crypto**: companion `am3`에도 i32 루프 버전과 BCE가 있다. Tier 1.5가 매 반복의 인터럽트 비용을 차감하면 `bnpMultiplyTo`·`bnpSquareTo`의 역순 채우기 직전에 남은 예산이 `n+64` 이하일 때가 있다. 이때 `preExtend`가 포기해 큰 인덱스부터 저장하면서 배열이 희소해지고 이후 `am3`가 fast-array 가드에서 계속 탈락했다. 쓰기 전에 먼저 poll하고 예외와 새 예산을 확인하도록 수정. 35회 실행 계측에서 예산 부족 31/1120·9/236→0건, `am3` 일반 경로 반복 434만→102만(Tier 1.5 106만). M4g 조건의 Crypto 7라운드 중앙값 1.826~2.052→1.009(0.69~1.20). M4h 조건에서 수정 뒤 companion 사용/미사용 babylon 1.066/1.095, esprima 1.035/1.035. companion 직접 호출을 다시 켰고 admission은 `memberdirect` 유지. **intrinsic**: `charCodeAt`은 int32 인덱스로 Latin-1·UTF-16을 읽고 범위 밖은 NaN. babylon `fullCharCodeAtPos`의 입력은 평탄화 뒤에도 rope 태그여서 8회 연속 deopt했다. ABI 끝에 `JSStringRope.left` 오프셋을 추가해 전체 길이와 같은 평탄한 자식도 허용하니 재컴파일 뒤에도 intrinsic 유지. `Function.prototype.call`은 bytecode 함수를 확인하고 예외 간선을 유지한 채 대상에 직접 인자를 넘긴다. **ALL 전용**: 120명령 이상은 첫 무효화 때 포기(`norecsize=120`), 숫자만 관측한 자체 속성 가드는 int32·double 모두 허용(`narrowhints`로 해제, RayTrace 무효화 21~23→5). **속도**(16개 interleaved 7라운드씩, O2/Tier 1.5, a7308d0 재측정→수정 뒤 2회, M5a rebase 전, 순서 geomean·Crypto 제외·DeltaBlue·RayTrace·Crypto·babylon): ALL 1.019·1.008·1.028·1.045·1.204·1.118→1.002·1.003·0.998·0.975·0.995·1.014 / 0.991·0.985·0.933·0.986·1.072·1.131. ALL acorn 1.007→1.003/0.952. 정책 1.010·1.002·0.995·1.011·1.146·0.946→0.994·1.007·0.980·0.954·0.818·0.992 / 0.995·0.995·1.021·1.008·0.993·0.943. 첫 실행은 부하가 170을 넘어 편차가 큼(ALL DeltaBlue 0.44~4.37). 재측정 ALL Crypto 0.86~1.22·babylon 1.04~1.19, 정책 Crypto 0.85~1.46. 11라운드 교차 비교에서 companion 사용/미사용 babylon 1.013/1.043, esprima 0.982/0.986. **비용**(`TestMIRO2PolicyCost`, WT+RayTrace, 모듈별 min-of-3): M4h 합계 +9.9%·bytes −14%·acorn +22~54%·RayTrace +58%. 수정 뒤 한 프로세스에서 4회 합계 −3.8~+4.3%(3회는 postcss의 Tier 1.5 집계에 O2 함수 하나 섞임). 워크로드별 별도 프로세스 2회 합계 −5.0%/−2.6%, bytes −14.8%/−14.4%, acorn +6.5%/−8.8%, RayTrace +46.7%/+43.3%. RayTrace의 컴파일 비용과 babylon의 실행 시간 격차는 남음. | `TestMIRO2FillLowBudget`·`Companions`·`Intrinsics`·`CharCodeAtRope`·`NumberHints`·`RecompileSize`, `TestIntrinsicLoadsStayGuarded`, `TestMIRO2AdmitBisect`·`PolicyMeasure`·`PolicyCost`·`Measure`, `make build-linux` |
| M4j (O2-everywhere 인라인 숫자 가드와 RayTrace 재컴파일) | 완료(`mir-v15`, 병합 시 재번호). M4i의 숫자 가드를 인라인 본문의 이항 산술 연산에 직접 쓰이는 자체 속성에도 적용했다. 인라인 읽기를 모두 넓히면 Richards가 31라운드씩 두 번 3~4% 느려져 비트 연산·인덱스 등은 그대로 뒀다. RayTrace의 Color.blend·Sphere.intersect·Engine.getReflectionRay에서 deopt 40→0, 무효화 5→0, 컴파일 32→27회. 사라진 본문 119,293 B 중 O2 재시도 2회가 35,109 B, Tier 1.5 재컴파일 3회가 84,184 B다. **비용**(워크로드별 별도 프로세스, 모듈별 min-of-3, Tier 1.5 대비) RayTrace Cranelift +45.4→+19.1%, 크기 +31.5→−1.1%, Web Tooling 8개와 합계 Cranelift −0.4→−1.1%, 크기 −19.5→−20.2%. 부하 100을 넘긴 첫 실행은 RayTrace +75.1→+42.1%, 별도 3회 중앙값은 +51.5→+9.1%. **실행 시간**(16개, 교차 7라운드, O2/Tier 1.5) ALL 기하평균 1.003→1.008/0.989, RayTrace 0.976→0.930/0.918, 정책 기하평균 0.981·RayTrace 0.996. | [함수별 비용·측정 범위](research/mir-milestones.md#m4j--o2-everywhere의-raytrace-컴파일-비용), `TestMIRO2InlineNumberHints`·`CostCauses`·`PolicyCost`·`PolicyMeasure`·`Measure` |
| M4k (O2-all에서 Tier 1.5 제거) | 구현 완료(`d978342`, 코드 생성기 버전 유지), **기본값 전환 보류**. [16개 입력의 Tier 1.5 항목 99개](research/mir-milestones.md#m4k--tier-15-없는-o2-all) 중 45개는 일부 호출의 인라인 실패(RayTrace 5개 포함), 49개는 O2 입력·피드백 부족, 5개는 매핑된 인자였다. 일부만 인라인해도 이득을 평가하고 거절·포기하면 기존 Tier 1에 남긴다. O0 + `QNGG_MIR_O2_ALL=1`의 비용 측정에서 1,220/1,220개가 O2, `bf05ebf` 기본값 대비 Cranelift −15.8%, 크기 −24.4%. 부하가 낮아진 뒤 교차 재측정한 시간비는 Octane 1.002(31쌍, DeltaBlue 1.042, Crypto 1.065, RayTrace 0.938), Web Tooling 1.013(11쌍)으로 실행 시간 기준을 넘었다. M5d 정책 모드를 유지한다. |
| M4l (strict O2 무효화·재설치) | 구현 완료(`0882bd6`, `mir-v17`), **기본값 전환 보류**. 배열 루프의 속성 가드 실패를 해당 명령에서 처리하고 실패한 호출의 재인라인을 막았다. 인라인한 큰 함수도 한 번 재컴파일하며 대체 코드 설치가 거절되면 새 피드백으로 한 번만 재시도한다. `eec4b20` 기본값 대비 Octane 31쌍씩 기하평균 0.989·0.986, 51쌍 재측정 DeltaBlue 1.007·Crypto 0.968·NavierStokes 1.016. WT 기하평균 0.981·1.021, 부하가 낮아진 뒤 15쌍 1.002(babylon 1.062·chai 1.039·esprima 0.943). WT + RayTrace Cranelift −18.3%, 크기 −24.3%. Marked 13쌍 캐시 없이 1.002, 메모리 캐시 1.008. WT가 반복 통과하지 못해 정책 모드를 유지한다. | [함수별 진단·범위](research/mir-milestones.md#m4l--strict-o2의-무효화와-재설치), `TestMIRO2ArrayFieldMiss`·`TestMIRO2LargeInlineMiss`·`TestMIRO2RetryInstall` |
| M4m (strict O2 재귀 호출·문자열 루프) | 구현 완료(`458ba3f`, `mir-v18`), **기본값 전환 보류**. fast ABI 자기 호출의 가드를 호출 위치에 두고 분기를 건너는 세 인자 Math.min/max를 특수화했다. 큰 문자열 루프의 속성 가드 실패는 해당 IC에서 처리한다. `f6f73f1` 기본값 대비 검증 후 재측정한 Octane 31쌍씩 기하평균 0.981·0.975, WT 11쌍씩 1.005·0.985. chai 0.986·0.991로 회복했지만 babylon 1.053·1.051, source-map 1.031·1.015로 WT 기준을 반복 통과하지 못했다. 예산 1,024 실험도 WT 1.007·0.975로 기본 예산 256을 유지한다. WT + RayTrace Cranelift −13.4%, 크기 −23.4%. Marked 11쌍 캐시 없이 0.989, 메모리 캐시 1.018. | [함수별 진단·범위](research/mir-milestones.md#m4m--strict-o2의-재귀-호출과-문자열-루프), `TestMIRO2RecursiveRebind`·`TestMIRO2MinMaxThree`·`TestMIRO2LengthLoopMiss` |
| M4n (strict O2 배치 간 fast ABI 호출) | 구현 완료(`ad46f01`, `mir-v19`), **기본값 전환 보류**. 비동기 strict에서 다른 모듈의 fast entry를 셀로 호출하고 기본 예산을 1,024로 늘렸다. [5회 로드 추적](research/mir-milestones.md#m4n--배치가-갈린-o2-호출)에서 미해결 대상 중앙값은 babylon 225→120, esprima 91→62였다. 부하가 내려간 두 번의 기본 정책 대비 시간비는 Octane 기하평균 0.990·0.978, WT 0.987·0.975였으나 DeltaBlue 1.027, Richards 1.021, babylon 1.043·1.056이 개별 기준을 넘었다. Cranelift 0.912·0.939, Wasm 0.700·0.706. |
| M4o (strict O2 기본값 전환) | 완료(`mir-v19` 그대로, 코드 생성 변경 없음). `QNGG_AOT_MIR`가 비어 있으면 기본 투기 계층이 strict O2(Tier 1.5 없음)다. `QNGG_MIR_O2_ALL=0`이나 명시적 `QNGG_AOT_MIR` 모드는 정책 모드(O2 + Tier 1.5)를 유지하고, legacy(`WithLegacyBaseline`, `off`)는 그대로다. **게이트 조정**: M4l~M4n에서 개별 Web Tooling 워크로드 한도(+3%)만 반복 실패했다(babylon 1.043~1.062, 첫 스냅샷 시점에 fast 진입점이 없는 호출 대상의 배치 타이밍). 반면 strict가 Octane geomean 0.975~0.990, WT geomean 0.975~0.987, Cranelift 0.91~0.94, bytes 0.70~0.71로 정책 모드보다 낫다. 그래서 개별 워크로드 한도를 +6%로 올려 전환한다(Octane 스위트 한도 +3%: DeltaBlue 1.027, Richards 1.021). babylon은 남은 과제다. |
| M4p (strict O2 첫 배치의 fast entry) | 구현 완료(`ad9cc0c`, `mir-v20`). 직접 호출 승격 전에 셀을 예약하고 작은 함수는 먼저 컴파일돼도 fast entry를 내보낸다. 비동기 직접 대상의 IC 한도를 128개로 늘렸다. [M7 이전 babylon 추적](research/mir-milestones.md#m4p--strict-o2에서-첫-호출자와-다른-배치의-fast-entry)에서 미해결 대상 104·96→11·12개, 부하 12 미만에서 시작한 3회 중앙값은 정책 대비 1.005, 기본 대비 0.995였다. [M7 이후](research/mir-milestones.md#m7-이후-재측정) `2ca37a8` 대비 babylon 0.973, WT 0.993, Octane 1.001, Cranelift 1.053, 크기 1.166. 세 번 중 한 번씩 RayTrace 1.021·acorn 1.036으로 개별 한도를 넘었다. |
| M5a (O0 루프 버전 분리, 직접 호출 borrow, 컴파일 시간) | 구현(브랜치, mir-v12). 진입 검사 실패 시 일반 루프로 가고, 반복 중 실패하면 현재 반복의 시작 값으로 일반 루프에서 다시 실행한다(deopt 없음). 역순 배열 채우기까지 처리해 Crypto 6.369 → 0.939. `a7308d0` 대비 `TestMIRMeasure` 방식(spec off, O0/Tier 1 시간비, 31라운드 교차 측정)으로 Octane geomean 1.220 → **0.978**(라운드별 0.745~1.652), WT 8개 0.970 → **0.953**(0.790~1.307). Splay 1.043은 501회씩 5번 재측정 시 1.000(0.996~1.017). NavierStokes는 자동 Tier 2가 97%를 처리해 1.021이고, Tier 2도 끈 별도 실험은 5.295로 미달. WT 18개 Go + Cranelift 0.577(0.569~0.652), Marked cold start 캐시 없이 0.816, 메모리 캐시 1.021. 코퍼스 80,904개 중 86개 함수가 baseline으로 돌아간다. opcode 전체 지원과 기본값 전환은 남아 있다. | `535d47a`, [워크로드별 수치와 프로파일](research/mir-milestones.md#m5a--mir-o0와-tier-1-비교) |
| M5b (O0의 Tier 1 커버리지) | 완료(`mir-v14`). 전체 80,991개 중 baseline Tier 1이 실제로 컴파일한 **80,819개 함수·3,815,641개 명령어를 O0가 모두 처리**한다. M5a에서 O0가 거절한 86개 중 baseline으로 돌아간 함수는 Prettier #3550 하나였다. O0에서 재개에만 쓰는 인자·지역 변수 슬롯을 생략해 크기 제한을 해소했다. baseline도 거절한 `for…of` 조기 반환 84개는 `nip_catch`가 이미 제거한 반복자 프레임을 다시 꺼내지 않도록 수정했다. 사전 선별 뒤 O0는 80,903/80,904개를 컴파일하고 Prettier #12893은 양쪽 모두 Wasm 크기 제한을 넘는다. 선별 단계에서 제외한 87개는 함수 종류 37개, 명령어 수 3개, 첫 미지원 opcode가 `with_get_var` 24개·`eval` 11개·`using_check` 11개·`with_make_ref` 1개다. 코퍼스 밖의 계산된 클래스 이름과 변수 참조, 반복자 opcode도 추가했다. 기본값은 그대로다. | `TestMIRO0Corpus`(함수별 Tier 1 대조·IC 수·MIR·Wasm 검증), `TestMIRO0Coverage`, `TestMIRO0HelperOpcodes` |
| M5c (O0 NavierStokes, 자동 Tier 2 제외) | 완료(`mir-v16`, 병합 시 재번호). 캡처한 너비를 진입 시 검사하고 배열 인덱스와 반복 횟수를 별개로 처리한다. 숫자 계산과 누산값을 f64로 유지하고, 여러 배열에 쓸 때는 별칭과 범위를 먼저 검사한다. 실패 시 현재 반복부터 일반 루프에서 다시 실행한다(deopt 없음). `002870e` 대비 NavierStokes O0/Tier 1 시간비(spec off, 자동 Tier 2 off, 101라운드 교차 측정 중앙값)는 5.192(2.573~6.163) → **0.913**(0.241~2.300). 자동 Tier 2를 허용한 기본 측정 31라운드에서 Octane geomean 0.977 → 0.973, WT 8개 0.975 → 0.975. | `ab64f32`, `a875a80`, `TestMIRO0GridLoops`·`TestMIRO0LoopFallback`, [측정 스위치와 Wasm 비교](research/mir-milestones.md#m5c--자동-tier-2-없이-navierstokes-실행) |
| M5d (MIR 기본값 전환) | 구현 완료(브랜치, `mir-v16`·`baseline-v2.17` 유지). O0 + O2 정책 모드로 전환하고 한 릴리스 동안 `aot.WithLegacyBaseline()`을 제공한다. 기본값/기존 경로 실행 시간비(31라운드 교차 측정, 라운드별 기하평균의 중앙값)는 Octane 0.994, WT 8개 0.968. DeltaBlue 1.037·Splay 1.054는 101라운드 재측정에서 1.018·1.011. WT 18개 Go + Cranelift 7라운드 0.691. Marked 시작 시간 15라운드 캐시 없이 0.919, 메모리 캐시 0.938. Tier 2 Compute·SIMDTypedArray·SIMDKernels 0.998·0.991·1.007. 기본값 전체 테스트와 off·o0·o2·o2 ALL의 aot 테스트 통과. | `c5f1a6b`, `a5de82c`, `TestLegacyBaseline`·`TestMIRDefaultMeasure`·`TestMIRMeasureWTCompile`, [범위와 재측정](research/mir-milestones.md#m5d-기본-컴파일러-전환-측정) |
| M5e (O0 Go 컴파일 시간) | 구현 완료(`mir-v18`·`baseline-v2.17` 유지). O0 함수를 최대 8개씩 병렬 컴파일하고 순서대로 모듈을 조립한다. RC 삽입 계획·예외 출구를 ID로 찾고 중복 순회와 Wasm 버퍼 복사를 줄였다. `9b1e8a6` 대비 WT 18개 O0/legacy 시간비(5쌍 중앙값)는 Go 2.229 → **0.723**, Go + Cranelift 0.692 → **0.545**. 캐시 없는 Marked 시작 시간(7쌍)은 873 → 819 ms. 코퍼스 60개와 측정 입력 16개의 O0 Wasm 해시가 모두 일치했다. | `5c61c3d`, `BenchmarkMIRO0Compile`·`TestMIRO0Parallel`, [프로파일과 교차 측정](research/mir-milestones.md#m5e--mir-o0의-go-컴파일-시간) |
| M6 (자동 Tier 2 배열 커널) | 구현 완료(브랜치). 기본값과 o0에서 plain Array·Float64Array의 진입 검사와 루프 분석을 MIR로 옮기고 SIMD·4배 unroll은 `ir`로 하강한다. NavierStokes 7개 진입점과 Wasm 바이트 동일. 9라운드 시간비 중앙값은 Compute 0.994, SIMDTypedArray 0.982, SIMDKernels 1.007, NavierStokes 0.997. `mir-v16`·`baseline-v2.17`·`tier2-shared-v3` 유지. | `0f3792f`, `TestArrayVersions`·`TestTier2KernelTransitions`·[승격 범위와 측정](research/mir-milestones.md#m6--자동-tier-2의-배열-커널) |
| M7 (baseline 삭제) | 구현 완료(브랜치). 기존 Tier 1·1.5 컴파일러와 정책 모드, `WithLegacyBaseline`·`LegacyBaseline`을 제거했다. `QNGG_AOT_MIR`·`QNGG_MIR_O2_ALL`은 무시한다. O2 거절 시 O0를 유지한다. 모듈 조립·IC·피드백·직접 호출과 투기 없는 내부 fast 진입점은 `rtmod`로 옮겼다. `eacf0e0` 대비 측정 입력 16개와 코퍼스 60개의 O0·O2(고정 피드백) Wasm 해시가 모두 일치한다. `mir-v19` 유지, 캐시 키 변경. | [의존성 분류와 검증](research/mir-milestones.md#m7-dependency-inventory-at-eacf0e0), `TestMIRO0Corpus` 80,903/80,904 |
| M7b (내부 fast 진입점의 MIR 전환) | 구현 완료(`mir-v21`). 배치 사본과 O2가 거절한 fast 진입점을 MIR O0로 컴파일한다. 인수는 Wasm 매개변수로 전달하며 투기와 deopt는 사용하지 않는다. 이전 코드 생성기를 삭제하고 O2 피드백·인라인 분석·배치 구성·직접 호출을 `mir/spec`으로 옮겼다. `rtmod`에는 ABI·사전 필터·모듈 조립·바인딩 메타데이터가 남았다. `83b538a` 대비 입력 76개의 O0 Wasm 해시가 모두 일치한다. | [파일별 분류와 반복 측정](research/mir-milestones.md#m7b--generic-fast-entries-and-the-runtime-module-boundary), `TestMIRGenericFast` |

배경 조사(`mir-inventory-*.md`)와 baseline 시절 문서(`aot-codegen-hot-loops.md`, `perf-v2-roadmap.md`, `aot-v2-plan.md`)는 삭제했다. `80bb750` 이전 git 기록에 있다.

## 0. 요약

- **최종 구조.** 인터프리터 → **MIR O0**(Tier 1 대체: 빠른 컴파일, feedback 수집, speculation 없음) → **MIR O2**(Tier 1.5와 자동 Tier 2 대체: feedback 기반 speculation, 인라이닝, guard 이동). 두 단계는 같은 front end와 back end를 쓰고, pass 구성만 다르다.
- **핵심 전제는 함수 중간 deopt.** O2의 guard가 실패하면 그 지점의 frame state로 **QuickJS 인터프리터 프레임을 재구성해 같은 pc에서 이어서 실행**한다. QuickJS의 generator resume 경로(`JS_CALL_FLAG_GENERATOR`)를 재사용한다. 필요한 것은 C 헬퍼와 `quickjs.patch` 한 줄(derived constructor의 `OP_init_ctor`)이다. deopt 뒤 그 호출의 나머지가 인터프리터 속도로 도는 "성능 절벽"은 M0에서 측정하고, 크면 루프 헤더 한정 O0 OSR 진입을 M4c에 넣는다.
- **참조 카운트는 IR의 일급 개념.** `Dup`/`Free`는 최적화가 끝난 뒤 Perceus식 pass가 삽입하고, 소유권 verifier가 검사한다. 지금 `borrow.go`, `this_borrow.go`, `refcount.go`에 흩어진 패턴 매칭을 대체한다.
- **기존 Tier 2 `ir`은 확장하지 않고 새 패키지 `aot/internal/mir`를 만든다.** `ir`은 동결된 계약이고 공개 API(`aot.Compile`/`Bind`)가 기대고 있다. 대신 지배자 트리, 루프, 병렬 move, 구조화(Beyond Relooper), 테스트 오라클은 추출해서 같이 쓴다.
- **단계는 M0~M7.** 각 단계는 따로 병합되고 측정 가능한 종료 조건이 있다.
  - M0에서 baseline에 인위적 deopt를 넣어(baseline deopt stress) 재개 헬퍼를 MIR 없이 전체 테스트 코퍼스로 먼저 검증한다.
  - M2는 opcode 일부로 시작하고, 미지원 op가 있는 함수는 baseline이 맡는다.
  - **M4(O2가 Tier 1.5를 대체)가 1차 완료 지점**이다. 그 자체로 가치가 있고, baseline은 emitter 하나짜리 약 18k줄로 줄어든다.
  - M5~M7(baseline 완전 삭제)은 최종 목표로 유지하되, M4 뒤 결정 지점(M4.5)에서 컴파일 시간과 유지보수 데이터로 착수를 확정한다.

---

## 1. 동기

### 1.1 지금 baseline의 구조적 한계

조사 결과(baseline 36k줄, 테스트 제외)를 요약하면 다음과 같다.

| 한계 | 결과 |
|---|---|
| IR이 없다. 바이트코드를 한 번 훑으며 Wasm 바이트를 바로 쓴다 (`emit.go`, `compile.go`) | 같은 opcode를 처리하는 emitter가 4벌이다: 메인 `funcCompiler`, `inlineEmitter`(41개 메서드), `loopver_ops.go`, `escape_emit.go`의 fused tail. intrinsic은 두 번 구현돼 있다. 의미 수정 하나를 네 곳에 해야 한다 |
| 최적화가 명령어 인덱스 창이나 같은 블록 인접성을 찾는 패턴 매칭이다 (borrow 계획, `findPairedMethodCall`, `sameBlockPureBetween`, fused 객체 리터럴, dead ctor, `b.end-2` fused compare) | 바이트코드 모양이 조금만 달라도 최적화가 꺼진다 |
| 함수 중간 deopt가 없다 | speculation은 부수효과 이전 구간(pure prefix)에서만 가능하다. 인라인 본문은 No-Throw-After-Mutation 규칙에 묶인다. 루프 unboxing은 매 반복 상태를 복사해 두는 rollback 사본이 필요하고, 이 복사가 반복마다 저장 4번으로 측정됐다 (삭제된 `aot-codegen-hot-loops.md`) |
| guard를 매 사용마다 검사하고 끌어올리지 못한다 | shape_id, `proto_epoch`, IC 테이블 순회를 접근마다 한다. 호출 guard hoisting은 "안전하게 할 수 없음"으로 기각됐다 |
| 표현(representation)이 값 단위가 아니라 슬롯 단위다 | 루프 카운터가 f64로 남고 상수가 스필된다. Wasm 로컬을 재사용하지 않아 `maxBaselineSSACost` 같은 상한이 생겼다 |
| speculation이 한 번뿐이다 | 설치가 거절되면 `specDone`이 영구히 켜진다. deopt하면 영원히 Tier 1이다. 산술 feedback과 인자 타입 feedback이 없다. IC가 없는 함수(예: `set_bnd`)는 speculation 예산을 받지 못한다 |
| refcount 검증이 바이트코드 수준 모델만 본다 (`verify.go`) | borrow·생략 최적화는 "구성상 옳다"로만 보장되고, 검사기가 없다 |

### 1.2 Tier 2 `ir`을 그대로 키우지 않는 이유

Tier 2 IR은 SSA 골격, verifier, CFG 유틸, Braun SSA builder, 구조화 코드, 오라클 체인(QuickJS ↔ irinterp ↔ Wasmtime)이 좋다. 하지만 값 모델과 side-exit 모델이 일반 JS와 맞지 않는다.

- **정적 타입만 있다.** `Kind`가 닫힌 enum이고, 비테스트 코드 약 260곳에서 switch한다. JSValue kind와 int32 kind가 없다.
- **효과 모델이 없다.** 효과 분류가 세 곳에 하드코딩돼 있다 (`func.go:107`, `post.go:79`, `shared.go:937`).
- **"컴파일된 코드는 JS를 실행하지 않는다"는 가정이 분석에 박혀 있다.** capture 불변성, ERG 진입 증명, `Mutated` 요약이 그렇다.
- **`TermBail`은 코드 하나만 가진다.** pc와 살아 있는 값이 없어서 재시작만 가능하다.
- **`ir.go`는 동결된 계약 파일이다.** 공개 Tier 2 API와 캐시 ABI가 거기에 기대고 있다.

그래서 **새 패키지를 만들고, 재사용할 부분은 추출해서 공유한다** (D1).

### 1.3 목표와 비목표

**목표**
1. O2가 Octane 전체에서 Tier 1.5보다 빠르다. 첫 측정 목표는 M0 E1 상한 실험으로 정한다.
2. O0가 Tier 1과 같은 컴파일 시간과 실행 성능을 내서 baseline을 삭제할 수 있다.
3. 최적화마다 emitter를 따로 두지 않는다. 최적화는 IR pass이고, emitter는 하나다.
4. 정확성 장치가 지금보다 강해진다: 소유권 verifier, deopt stress 모드, 기존 parity/fuzz/leak 테스트를 전부 재사용한다.

**비목표**
- generator, async, `with`, direct eval 컴파일. 지금처럼 인터프리터에 남긴다.
- moving GC, tracing JIT. `perf-v2-roadmap.md` §4의 결론을 유지한다.
- 공개 Tier 2 API(`aot.Compile`/`Load`/`Bind`, 격리된 `Instance`)의 계약 변경. 이 API는 계속 `ir`/`wasmgen`을 쓴다.
- Wasm exception handling, GC, stack switching 같은 새 Wasm 기능 사용. Wasm 예외는 wasmtime-pure-go에 바인딩(`SetWasmExceptions`, `config_feat_gc.go:24`)이 있지만 켜져 있지 않고, C 런타임도 EH 없이 빌드된다. stack switching은 바인딩이 없다. 모든 탈출은 협조적(cooperative)으로 구현한다.

---

## 2. 최종 아키텍처

```
                      call_count ≥ tierup
  Interpreter ───────────────────────────────▶ MIR O0  (aot_slot)
      ▲                                          │  IC feedback 수집, 호출/루프 예산
      │ deopt: 프레임 재구성 후 pc부터 재개        │  예산 소진
      │                                          ▼
      └──────────────────────────────────── MIR O2  (aot_slot, O0는 aot_fallback_slot)
                         guard 실패                │  사이트별 deopt 횟수 초과 시 무효화
                                                  └──▶ aot_slot = O0, 재-speculation 예산 재설정
```

- **슬롯 사용.** 지금의 두 슬롯(`aot_slot`, `aot_fallback_slot`)으로 충분하다. O2 진입 guard가 거절하면 `aot_fallback_slot`(O0)으로 넘어간다. 지금 Tier 2의 fallback 방식과 같다. O2 함수 중간의 guard 실패는 인터프리터 재개로 간다.
- **feedback.** O0가 지금 Tier 1과 같은 `aot_ic` 레이아웃으로 기록한다. `aot/speculate_feedback.go`의 디코더를 그대로 쓴다.
- **컴파일 스레드.** O0는 지금 tier-up처럼 JS 스레드에서 동기로 컴파일한다. O2는 지금 speculation worker처럼 백그라운드에서 배치 컴파일한다.
- **패키지.**

| 패키지 | 역할 | 출처 |
|---|---|---|
| `aot/internal/mir` | 데이터 구조, op 테이블, verifier, printer, pass 관리자, 분석(dom/loop/liveness/use list) | 신규. `ir`의 dom/loops/moves/finalize는 일반화해서 가져온다 |
| `aot/internal/mir/build` | `qjsbc` → MIR: SSA 구성, frame state, IC 사이트 번호, 인라이닝 접합 | 신규. Braun 방식은 `unit/builder.go`를 참고한다 |
| `aot/internal/mir/opt` | speculation 하강, GVN, LICM, 범위 분석, BCE, scalar replacement, 표현 선택, RC 삽입 | 신규. baseline 분석 로직을 포팅한다 |
| `aot/internal/mir/codegen` | low-level 하강, out-of-SSA, 로컬 할당, 구조화, Wasm 방출, deopt exit | 신규. `wasmgen/structure.go`, `baseline/emit.go`에서 추출한다 |
| `aot/internal/rtabi` | 런타임 import 목록, ABI offset 검증, IC 레이아웃 상수 | `baseline/abi.go`, `abi_gen.go`에서 추출해 baseline과 MIR가 공유한다 |
| `aot/internal/wasmmod` | 모듈 조립(타입, import, export, 공용 헬퍼 `$call0..3` 등) | `baseline/emit.go`에서 추출한다 |

---

## 3. 핵심 설계 결정

각 결정은 M0 측정으로 뒤집힐 수 있다. 뒤집히면 이 문서를 갱신한다.

**D1. 새 패키지 `mir`. Tier 2 `ir`은 확장하지 않는다.**
- 이유: §1.2.
- 기각한 대안: `ir`에 `KindValue`를 추가하는 방식. 동결된 계약과 공개 API 캐시 ABI를 깨고, 정적 타입 가정이 분석 곳곳에 남는다.

**D2. deopt 대상은 QuickJS 인터프리터. generator resume 경로로 프레임을 재구성한다.**
- 이유:
  - QuickJS는 이미 "임의 pc, 스택, 로컬에서 재개"를 할 수 있다: `JS_CallInternal(..., JS_CALL_FLAG_GENERATOR)` + `JSAsyncFunctionState`, `quickjs.c:18267-18287`.
  - `JS_FUNC_NORMAL` 함수도 `done:` 경로가 올바르게 정리한다. `throw_flag`로 "예외 상태로 재개"도 바로 된다.
  - pc는 바이트코드 오프셋을 그대로 쓴다. 단, 지금 `cur_pc`는 backtrace용 규약이다(dispatch는 `byte_code_buf+1`을 쓴다). 재개에 필요한 "명령어 시작 오프셋"은 builder가 frame state에 따로 기록한다.
- **필요한 `quickjs.patch` 수정:** `OP_init_ctor`가 `JS_GetPrototype(ctx, func_obj)`를 쓴다(`quickjs.c:18837`). generator 경로에서 `func_obj`는 `JSAsyncFunctionState` 포인터를 int 태그로 감싼 값이라, `super()` 이전에서 deopt하면 엉뚱한 prototype으로 super를 호출한다. `sf->cur_func`로 바꾼다. 본문에서 `func_obj`를 직접 쓰는 곳은 이 한 곳뿐이다.
- 기각한 대안:
  - **(a) 재개 지점마다 O0 진입점.** 최종 구조에서 O0는 어차피 fallback 슬롯에 있으므로 "baseline을 남겨야 한다"는 기각 이유가 되지 않는다. 기각 이유는 진입점이 많으면 O0 본문이 dispatcher 형태가 되어 O0 품질과 컴파일 시간이 나빠진다는 것이다. 다만 **루프 헤더에 한정한 O0 OSR 진입**은 M0 E6 결과가 나쁘면 M4c에 넣는다.
  - **(c) Wasm stack switching / 예외.** stack switching은 바인딩이 없고, 예외는 꺼져 있다(§1.3).
- **비용(성능 절벽):** deopt 뒤 그 호출의 나머지는 인터프리터 속도로 돈다. 지금은 guard가 실패해도 Tier 1 속도(fallback 슬롯, loopver fallback 루프)로 떨어지므로, 한 번 호출되는 긴 루프에서 끌어올린 guard가 깨지면 지금보다 느려질 수 있다. M0 E6에서 측정한다.

**D3. 예외: try 영역 안에서는 명시적 예외 edge, 밖에서는 암시적 반환.**
- **try 밖:** throw 가능한 op가 예외를 내면, 살아 있는 소유 값을 정리하고 `JS_EXCEPTION`을 반환한다. 정리 코드는 liveness 순서로 공유되는 cleanup 체인으로 만든다(지금의 waterfall을 일반화).
- **try 안:** throw 가능한 op가 블록을 끝내고, 종결자 `TermTry{Normal, Handler}`를 둔다. handler 블록은 `OpCatch`로 시작한다. handler의 phi는 throw 지점마다 로컬 상태를 받는다. Braun builder가 그대로 처리한다.
  - handler edge는 먼저 `JS_IsUncatchableError`를 검사한다. interrupt 같은 잡을 수 없는 예외는 handler로 가지 않고 반환한다.
  - for-of 표지(pos==0)를 지나는 unwinding은 `JS_IteratorClose`를 부른다(`quickjs.c:21114-21125`). 이것은 `MayRunJS`이므로 `TermTry`의 예외 경로에 명시한다.
- **O2의 선택지:** feedback에서 catch가 실행된 적 없으면, 예외 edge를 "throw_flag로 deopt"로 바꿔 catch 블록을 컴파일하지 않는다(SpiderMonkey Warp 방식). O0는 항상 catch를 컴파일한다. baseline 대체 조건이기 때문이다.

**D4. 참조 카운트: Perceus식 삽입 pass와 소유권 verifier.**
- op마다 피연산자별로 **consume**(소유권을 가져감) 또는 **borrow**를 선언한다. 결과는 owned이거나, 특정 피연산자에서 빌린 borrowed다.
- 최적화가 끝난 뒤 RC pass가 liveness 기반으로 `Dup`/`Free`를 넣는다(마지막 사용에서 해제, 분기마다 균형).
- **borrow 규칙:**
  - SSA 인자와 `this`에서 빌린 값은 `MayRunJS`를 넘어도 유효하다. 호출자가 소유하기 때문이다.
  - 힙 위치(`LoadSlot`, `LoadElem`)에서 빌린 값은 owner가 살아 있는 것만으로는 유효하지 않다. 그 카테고리에 쓰기가 있거나 `MayRunJS`를 만나면 borrow가 끝난다. 그 너머에서 쓰려면 `Dup`해야 한다.
  - frame state가 참조하는 값은 liveness를 늘리는 borrow 사용이다.
- **해제 시점 차이(결정):** 마지막 사용에서 일찍 해제하면 `WeakRef.deref()`와 host finalizer가 실행되는 시점이 인터프리터와 달라질 수 있다. 언어 의미상 허용되는 범위로 보고 허용한다. 테스트는 GC 시점에 의존하지 않게 쓴다.
- borrow 추론과 `Dup`/`Free` 상쇄로 baseline의 borrow 최적화를 대체한다.
- `mir.VerifyOwnership`가 모든 경로(예외 경로와 deopt 경로 포함)에서 소유권의 형식 상태(typestate)가 균형인지 검사한다.

**D5. 효과 모델: 힙 카테고리 + `MayRunJS`.**
- op마다 다음을 가진다:
  - `Reads`/`Writes` 비트셋: `ObjSlots`, `Elements`, `ArrayLen`, `TAData`, `Globals`, `VarRefs`, `ShapesProto`(shape 전이와 `proto_epoch`), `Alloc`, `ExcState`
  - `MayThrow`, `MayDeopt`
  - `MayRunJS`: 모든 카테고리를 읽고 쓰며, 객체를 해제할 수 있다
  - `MayRelease`: 객체 해제를 일으킬 수 있다(`ShapesProto` 쓰기를 함의)
  - `ObservesFrames`: 프레임 체인을 관측한다. `MayThrow`, `MayRunJS`, 인라인 루프 안의 `InterruptPoll`(interrupt 예외의 backtrace), `import.meta`, dynamic import가 해당한다. D9에서 쓴다.
- **`Alloc`은 `MayRelease`를 함의한다.** 할당이 `js_trigger_gc` → `JS_RunGC`를 일으키고(`quickjs.c:1683-1701`, `6341`), cycle 수집이 prototype이나 pinned 함수를 해제하면 `proto_epoch`이 오른다(`quickjs.patch:752-772`).
- **카테고리 세부:**
  - `Elements`는 backing store 포인터와 `u.array.count`를 포함한다(append가 realloc한다).
  - `TAData`는 base와 length를 포함한다(detach, resize).
  - `cur_pc` 저장은 별도 카테고리로 둔다.
  - 인라인 shape 비교는 포인터가 아니라 `shape_id`로 한다. QuickJS는 공유되지 않는 shape를 제자리에서 고친다.
- **전제를 assert로 고정한다:** interrupt handler와 Go host class finalizer는 JS에 재진입하지 않는다. FinalizationRegistry 콜백은 job으로 미뤄진다(`quickjs.c:63863`).
- GVN, LICM, guard 제거의 정당성은 전부 이 모델에서만 나온다. 효과 하드코딩은 금지하고, op 테이블에만 둔다.

**D6. 타입과 표현을 분리한다.**
- **타입:** 가능한 JS 값 집합 비트셋 — Undefined, Null, Bool, Int32, Double, String, Symbol, BigInt, Object, Uninit. Object에는 선택적으로 shape 사실을 붙인다.
- **표현(Rep):** `Tagged`(i64 JSValue), `Int32`, `Float64`, `Bool`(i32), `Ptr`(i32), `None`.
- 표현 선택 pass가 box/unbox 위치를 정한다. int32 산술은 overflow 시 deopt하는 `AddI32Checked` 등으로 표현한다. 이는 deopt가 있어야 가능하다.

**D7. back end: SSA → out-of-SSA → liveness 기반 로컬 할당 → 구조화 방출.**
- 로컬은 타입별 linear scan으로 재사용하고, phi 관련 값은 coalescing한다. baseline의 "로컬 수 × join 수" Cranelift 비용 문제를 구조적으로 줄인다.
- 구조화는 `wasmgen/structure.go`의 Beyond Relooper를 일반화한다. irreducible CFG는 baseline의 dispatcher 방식을 포팅한다.

**D8. high/low 두 수준의 op을 같은 자료구조에 둔다(Turboshaft 방식).**
- high op(`GetPropIC`, `CheckShape`, `LoadSlot` …)를 low op(`Load64 base+off`, `CallRT id`, `Box`, `Cmp`, `BrIf`)로 하강한 뒤 GVN과 DCE를 한 번 더 돈다.
- IC fast path 안의 shape 로드 공유, 같은 객체의 반복 untag 제거가 일반 pass로 된다.

**D9. 인라인된 프레임과 `Error.stack`: slow path에서만 lazy 프레임을 만든다.**
- 인라인된 코드가 `ObservesFrames` op(D5)를 실행하기 직전에만 그 callee의 `JSStackFrame`을 shadow stack에 연결한다. fast-ABI의 `$lazy_frame_enter`를 일반화한 것이다.
- guard 실패는 deopt가 프레임을 재구성하므로 추가 작업이 없다.
- 이로써 No-Throw-After-Mutation 규칙이 없어진다.

**D10. 무효화는 사용 시점 검사를 유지하되, 검사를 끌어올린다.**
- 코드 무효화(lazy deopt)는 M8 이후로 미룬다.
- `proto_epoch`, gconst 셀, `aot_num_elems` 검사는 guard op로 표현한다.
- **`proto_epoch`이 보호하는 것을 둘로 나눈다** (Q6의 답):
  - **(a) prototype 변이.** 의미가 바뀐다. `MayRunJS`나 명시적 prototype 쓰기에서만 생긴다. 이 guard는 그런 op가 없는 구간에서만 합치고 끌어올린다.
  - **(b) 해제 후 주소 재사용(ABA).** 컴파일 상수 포인터(`holder_ptr`, 기대 함수)를 소유하지 않아서 생긴다. guard의 anchor(receiver, callee SSA 값)가 구간 내내 살아 있으면 생길 수 없다. receiver의 shape가 proto chain을 잡고 있기 때문이다. 그래서 **끌어올린 guard에 의존하는 op는 anchor의 keepalive 사용으로 취급하고, RC pass가 이를 강제한다.** 이렇게 하면 `Free`와 `Alloc`은 (a) 종류의 guard를 죽이지 않는다.
- 대안으로, 컴파일된 코드가 `JSFunctionBytecode*`를 소유하고 함수 객체 대신 `function_bytecode` 포인터로 비교하면 함수 해제 시의 epoch bump와 CHURN 문제가 없어진다. M4b에서 검토한다.

---

## 4. MIR 명세

### 4.1 자료구조

```go
type Func struct {
    Blocks    []*Block      // Finalize 후 RPO
    Params    []*Value      // this, new_target, func_obj, argc, args...
    NumValues int
    States    []*FrameState // deopt/throw 지점의 상태
    Inlined   []InlineSite  // 인라인된 바이트코드와 호출 지점
    Sites     []ICSite      // O0 feedback 사이트 ↔ aot_ic 인덱스
}
type Value struct {
    ID    int
    Op    Op
    Type  TypeSet
    Rep   Rep
    Args  []*Value
    Block *Block
    Aux   int64       // 상수, atom, 사이트 번호, 헬퍼 id 등 (op별로 의미가 정해짐)
    State *FrameState // MayDeopt || (MayThrow && try 안) 인 op만
    uses  []*Value    // RAUW 헬퍼로만 수정
}
type Block struct {
    Phis, Insts []*Value
    Term        Term // Jump | Branch | Return | Throw | Try{Normal,Handler} | Deopt{State} | TailCall
    Preds, Succs []*Block
}
```

- `Deopt` 종결자는 "실행된 적 없는 블록"(feedback상 미도달)을 컴파일하지 않고 바로 deopt하게 할 때 쓴다. 이렇게 cold 코드를 쳐내는 것이 frame state로 늘어나는 코드 크기를 상쇄하는 주요 수단이다(§6.5).
- op 메타데이터는 op 번호로 인덱싱하는 테이블에 둔다: 시그니처, 효과, 피연산자별 소유권, throw/deopt 여부, 하강 함수. `ir`의 방식을 따른다.

### 4.2 op 계열

| 계열 | 예 | 효과 | 단계 |
|---|---|---|---|
| 상수·매개변수 | `Param`, `Const`(int, f64, bool, undefined, null, 상수풀 atom), `This`, `NewTarget`, `FuncObj`, `ArgCount` | 없음 | O0 |
| 일반 JS 연산 (런타임 헬퍼) | `GenericBinary`, `GenericCompare`, `ToNumber`, `GetProp`, `SetProp`, `GetElem`, `SetElem`, `DefineField`, `Delete`, `In`, `Instanceof`, `Typeof`, `Call`, `CallMethod`, `Construct`, `Apply`, `GetGlobal`, `PutGlobal`, iterator, closure, class, private field, spread, template, regexp, `SpecialObject`(arguments) | `MayRunJS`, `MayThrow` | O0 |
| IC 연산 (feedback 기록) | `GetPropIC`, `SetPropIC`, `GetGlobalIC`, `InstanceofIC`, `CallIC` | 일반 연산과 같음. fast path는 하강 시 인라인된다 | O0 |
| guard | `CheckShape`(shape_id 비교), `CheckProtoEpoch`, `CheckGConst`, `CheckTag`(int32/number/object/string), `CheckFunction(target)`, `CheckArrayFast`, `CheckNumElems`, `CheckBounds` | `MayDeopt` | O2 |
| 구체 연산 | `LoadSlot`, `StoreSlot`, `LoadElem`, `StoreElem`(dense, TypedArray, `ElemValue`), `ArrayLength`, `AddI32Checked`, f64 산술, 비교, `StringEq`, Math intrinsic, `CallCFunc`(`f_f` 계열), `DirectCall(slot)`, `FastCall`, `NewObjectFromShape` | 카테고리별 | O2 |
| 표현 | `Box`, `UnboxInt32`, `UnboxF64`, `ToBool` | 없음 | O0/O2 |
| 제어·런타임 | `InterruptPoll`, `StackCheck`, `Catch`, `CloseLoc` | `MayThrow` 등 | O0 |
| RC (RC pass만 생성) | `Dup`, `Free` | `Free`는 `MayRelease` | 후반 |
| 인라인 표지 | `InlineEnter`, `InlineExit` (frame state 연결과 lazy 프레임용) | 없음 | O2 |

O0의 op 집합은 baseline이 지원하는 바이트코드(`cfg.go` `isSupportedOp`)와 1:1로 대응해야 한다. 런타임 헬퍼 88개는 `rtabi`로 공유한다.

### 4.3 frame state

```go
type FrameState struct {
    PC     uint32       // 바이트코드 오프셋 (gosub 복제 전 원래 pc)
    Mode   ResumeMode   // ResumeAt: 이 명령을 다시 실행 | ResumeAfter: 결과를 스택에 넣고 다음 명령부터
    Args   []Slot
    Vars   []Slot
    Stack  []Slot       // catch offset 표지, iterator 3개 묶음, gosub 반환 pc(int)를 포함
    NewTarget, This Slot
    Outer  *FrameState  // 인라인된 경우 호출자 상태 (callee 결과 자리는 비워 둠)
    Callee *Value       // 인라인된 함수 객체
}
type Slot struct {
    V    *Value
    Kind SlotKind // Value | Const | Dead(undefined로 채움) | Virtual(scalar-replaced 객체 → 재구성 시 할당)
                  // | InVarRef(값이 SSA가 아니라 캡처용 JSVarRef 안에 있음)
}
```

- **builder가 모든 명령어 경계에서 만든다.** Braun builder는 변수 상태를 이미 들고 있다. 바이트코드 liveness로 죽은 var와 stack 슬롯은 `Dead`로 표시해 상태 크기를 줄인다.
- **같은 (사본 id, pc)의 상태는 하나만 만든다.** 여러 guard가 상태 하나와 exit 블록 하나를 공유한다. gosub 복제, 루프 버전, 인라인 사본은 원본 pc가 같아도 반환 pc 상수 등이 다르므로 사본 id로 구분한다.
- **캡처 변수가 있는 callee는 처음에는 인라인하지 않는다.** AOT의 `sf.var_refs`는 바깥 함수 크기라서 인라인된 callee의 var_ref를 담을 수 없다.
- **verifier 규칙:**
  - **checkpoint 불변식:** 상태가 찍힌 경계와 그 상태를 쓰는 guard 사이에 관측 가능한 쓰기(카테고리 쓰기, `MayRunJS`, `cur_pc` 이외의 store)가 없어야 한다. 없으면 `ResumeAt`이 이미 실행된 store나 call을 다시 실행한다. GVN, LICM, 하강이 guard를 옮긴 뒤에도 이 규칙을 지켜야 하고, 옮긴 guard는 새 위치의 상태를 받아야 한다(V8의 checkpoint와 같은 규칙).
  - frame state가 참조하는 값은 그 op를 지배해야 한다.
  - `ResumeAt` 상태의 스택 깊이는 해당 pc의 정적 스택 깊이(`funcCFG`가 이미 계산하는 값)와 같아야 한다.
  - `MayDeopt` op는 반드시 상태를 가진다.

### 4.4 verifier (`mir.Verify`)

`ir.Verify`의 SSA, 지배, RPO, edge 규칙에 다음을 더한다.

1. op 시그니처와 Rep 일치.
2. frame state 규칙(§4.3).
3. `TermTry` 규칙: handler 블록은 `Catch`로 시작하고, try 안의 throw 가능 op는 블록 끝에 있어야 한다.
4. 효과 규칙: `MayRunJS` op 뒤에서 그 이전 guard의 사실을 재사용하는 값이 없어야 한다. GVN 결과의 사후 검사용이다. §4.3의 checkpoint 불변식도 여기서 검사한다.
5. `VerifyOwnership`: RC pass 이후, 모든 경로(정상, 예외, deopt exit)에서 Tagged 값마다 소유권이 정확히 한 번씩 소비되는지 본다.

모든 pass 뒤에 debug 빌드나 테스트에서 실행한다(`QNGG_MIR_VERIFY=all`).

---

## 5. 파이프라인

| 순서 | pass | O0 | O2 | 대체하는 baseline 코드 |
|---|---|---|---|---|
| 1 | build: SSA, frame state, IC 사이트, gosub 복제 | ✓ | ✓ | `cfg.go`, `compile.go` 앞부분 |
| 2 | inline: feedback의 call target으로 그래프 접합, `Outer` 상태 연결 | | ✓ | `inline*.go`, `poly_inline`, `ctor_inline.go` |
| 3 | speculate: IC op + feedback → guard + 구체 op. 미도달 블록 → `Deopt` | | ✓ | `speculate.go`, `ic.go`의 speculation 부분, gconst |
| 4 | 타입 전파 + 표현 선택 (O0는 지역 1-pass) | 간이 | ✓ | `typeinfo.go`, `typeops.go`, `ops_arith_unboxed.go`, `loopver_unbox.go` |
| 5 | GVN/CSE + guard 중복 제거 | | ✓ | IC 재검사, `skipInlineLookup` |
| 6 | LICM (guard hoisting 포함) | | ✓ | `loopver.go`의 불변 hoisting |
| 7 | 범위 분석 + BCE | | ✓ | `loopver_range.go`, `loopver_bce.go`, Tier 2 ERG의 일부 |
| 8 | scalar replacement (frame state의 `Virtual` 슬롯) | | ✓ | `escape*.go` (~3k줄) |
| 9 | DCE | ✓ | ✓ | |
| 10 | 하강: high → low op, 다시 GVN과 DCE | ✓ | ✓ | `ops*.go`, `array.go`, `intrinsics.go`의 방출 템플릿 |
| 11 | RC 삽입 + borrow 추론 + `VerifyOwnership` | ✓ | ✓ | `refcount.go`, `borrow.go`, `this_borrow.go` |
| 12 | out-of-SSA, 로컬 할당, 구조화, 방출, deopt exit, cleanup 체인 | ✓ | ✓ | `emit.go`, 방출 부분, waterfall, dispatcher |

O0는 1, 4(간이), 9~12만 돈다. 컴파일 시간 예산은 §10에 둔다.

---

## 6. deopt 런타임

### 6.1 exit 하강 (Wasm 쪽)

인코딩은 세 후보를 M0 E7에서 비교해 정한다(Q1).
- (i) 공용 `$deopt` 블록 + `br_table` + 상태별 spill(아래 초안). 모든 guard의 live 값을 한 함수의 cold 영역까지 끌고 가 Cranelift regalloc에 부담을 줄 수 있다.
- (ii) 데이터 테이블 + 공용 spill 루틴.
- (iii) live 값을 매개변수로 받는 상태별 cold stub 함수로 `return_call`. tail call은 이미 켜져 있다(`wasm.go:152`). 본 함수의 regalloc 부담이 가장 작다.

초안 (i):
1. guard가 실패하면 함수의 공용 `$deopt` 블록으로 분기하면서 `stateID`를 로컬에 둔다.
2. `$deopt`는 `br_table`로 상태별 spill 시퀀스로 간다. 각 시퀀스는 다음을 한다:
   - 살아 있는 슬롯을 boxing해 shadow stack의 버퍼에 쓴다.
   - borrowed 값은 `Dup`한다. 버퍼가 소유한다.
   - `Virtual` 객체는 `NewObjectFromShape` + 필드 저장으로 재구성한다.
3. `qjs_rt_deopt_resume(ctx, funcObj, this, newTarget, argc, argv, buf, desc)`를 호출하고 결과를 그대로 반환한다. 반환하기 전에 함수의 나머지 소유 값을 정리한다. `new_target`은 direct call이 `rt->aot_cur_new_target`을 따로 관리하므로(`call.go:439`) 전역에서 읽지 않고 frame state로 넘긴다.
4. `desc`는 상태당 몇 개의 i32다: pc, nargs, nvars, sp, mode, 인라인 깊이. 코드 안의 상수로 넘긴다. 처음에는 데이터 테이블을 두지 않는다(Q1).

### 6.2 C 헬퍼 `qjs_rt_deopt_resume` (`aot_rt_abi.c`)

0. **AOT 프레임을 먼저 unlink한다.** `qjs_aot_dispatch`가 만든 `sf`가 `rt->current_stack_frame`에 남아 있으면(`aot_rt_abi.c:666-679`) 재개 프레임이 그 위에 쌓여 `Error.stack`에 같은 함수가 두 번 나온다. fast-ABI lazy frame도 같은 방식으로 처리한다.
1. 인라인 깊이만큼 가장 안쪽 프레임부터 처리한다.
2. 프레임마다 `async_func_init`과 같은 레이아웃의 블록(`args | vars | stack | var_refs`)을 할당하고 버퍼에서 채운다.
3. `cur_pc`, `cur_sp`를 맞추고 `JS_CallInternal(ctx, JS_MKPTR(JS_TAG_INT, s), this, new_target, argc, argv, JS_CALL_FLAG_GENERATOR)`를 호출한다.
4. 인라인된 프레임이면 그 결과를 호출자 상태의 스택 맨 위에 넣고, 호출자 프레임을 `ResumeAfter`로 재개한다.
5. 안쪽 프레임을 재개하기 전에, `cur_pc`가 설정된 호출자 프레임을 `rt->current_stack_frame`에 연결해 backtrace가 맞도록 한다.
6. **안쪽 프레임이 예외로 끝나면** 바깥 프레임을 `throw_flag=1`로 재개한다.
7. **인라인된 `new`**는 `JS_CallConstructorInternal`의 후처리(반환값이 객체가 아니면 `this`)를 헬퍼가 재현한다(`quickjs.c:21285-21290`).
8. `ResumeAfter`는 세 가지를 구분한다: 결과를 push, 결과를 버림(setter 등), tail 위치.
9. **진입 poll 처리.** `JS_CallInternal`은 generator 분기보다 먼저 `js_poll_interrupts`를 부른다(`quickjs.c:18263-18264`). interrupt가 걸리면 `done:`을 거치지 않고 `JS_EXCEPTION`을 반환하므로, 재구성한 프레임(dup한 값, 연결 상태로 바꾼 var_ref)이 남는다. 헬퍼는 반환 뒤 `sf->cur_sp != NULL`이면 미진입으로 보고 `async_func_free`와 같은 정리(`close_var_refs` 포함)를 한다. 정상 경로는 `done:`이 값을 해제하므로(`quickjs.c:21145-21153`) 버퍼, `cur_func`, `this`만 해제한다.

### 6.3 변환해야 하는 상태 (조사에서 확인한 차이)

| 항목 | AOT 쪽 | 인터프리터가 기대하는 것 | 처리 |
|---|---|---|---|
| 캡처된 변수 | prologue에서 만든 분리된(detached), GC 목록에 등록된 `JSVarRef`. AOT 프레임이 `sf.var_refs[i]`로 **소유**하고 epilogue에서 `free_var_ref`한다(`aot_rt_abi.c:698-702`, `aot_rt_ops.c:1603-1610`) | `var_buf`를 가리키는 연결된 var_ref. `sf->var_refs[]`는 **약한 포인터**다(`quickjs.c:7083-7085`) | 값을 먼저 `var_buf`로 옮긴다(union이라 순서가 중요, `quickjs.c:479-484`). refcount가 1이면 var_ref를 그냥 해제한다. 아니면 `remove_gc_object` → `is_detached=false`, `pvalue`, `var_ref_idx`, `stack_frame` 설정 → AOT 쪽 카운트를 내리고 AOT 슬롯을 NULL로 만든다. 역매핑은 `vardefs[].var_ref_idx`로 한다(`quickjs.c:17716`) |
| try/finally | gosub를 반환 스택별로 복제 | 스택에 반환 pc(int) | builder가 복제 전 pc와 반환 pc 상수를 frame state에 기록한다 |
| catch 표지, iterator | 표현이 제각각 | `JS_TAG_CATCH_OFFSET`, for-in/for-of 3개 묶음 | frame state의 `Const` 슬롯과 전용 SlotKind로 표현한다 |
| mapped `arguments` | `arg_buf`를 var_ref로 별칭 | | 처음에는 이런 함수를 O2 대상에서 뺀다 |
| 인라인된 함수의 `this`/`new_target` | 값으로 들고 있음 | 프레임 필드 | `Outer` 체인에 저장한다 |

### 6.4 정책

- **사이트별 deopt 카운터**는 Go 쪽에 두고, `qjs_rt_deopt_resume`이 사이트 id를 넘긴다. 임계값(기본 8)을 넘으면 그 O2를 무효화하고(`aot_slot = O0`) 예산을 재설정한다. 재컴파일할 때 그 사이트는 generic으로 둔다.
- **함수당 재컴파일은 최대 3회.** 그 뒤에는 O0에 머문다. 지금의 `specDone`(첫 실패에 영구 포기)을 대체한다.
- **코드 메모리 상한.** Wasmtime store는 인스턴스를 해제하지 못하고, 지금 Tier 1.5 table 슬롯도 회수하지 않는다. store당 재컴파일 총량 상한을 두고, 무효화된 함수의 table 슬롯을 회수한다.
- `qjs_rt_deopt`의 "영구 되돌리기"는 이 정책으로 바뀐다.

### 6.5 roadmap §4.2의 반론에 대한 답

`perf-v2-roadmap.md` §4.2는 "guard마다 state-map을 두면 Wasm 크기와 Cranelift 시간이 폭증한다"는 이유로 함수 중간 deopt를 기각했다. 이 설계는 이를 다음으로 줄인다.

1. **liveness로 죽은 슬롯을 지운다.** 상태 크기가 살아 있는 값 수로 줄어든다.
2. **상태와 exit를 pc 단위로 공유한다.**
3. **미도달 블록을 `Deopt`로 바꾼다.** cold 코드가 아예 생성되지 않는다.
4. **baseline의 fallback 사본이 없어진다.** 지금 있는 loopver fallback 루프, 인라인 bailout 재호출, rollback 복사가 사라진다.

5. **O0는 deopt하지 않으므로** frame state를 stress 모드에서만 만든다.

그래도 숫자로 확인해야 한다.
- 총량이 아니라 **함수별 (블록 수 × 로컬 수 × 바이트) 대비 Cranelift 시간의 분포와 p99**를 본다. 큰 함수 몇 개가 컴파일 시간을 지배하기 때문이다.
- **M0 E3/E7**(실측 상태 크기, exit 인코딩 비용)과 **M4 게이트**(코드 크기 +30% 이하, Cranelift 시간 +25% 이하)로 확인한다.

---

## 7. back end 세부

- **ABI.** `JSAOTFunc` 시그니처, `qjs_aot_dispatch`, `$call0..3`/`$callN`, fast ABI(인자를 Wasm 매개변수로, lazy frame)를 그대로 쓴다. `wasmmod`로 추출해 baseline과 같은 헬퍼 바이트를 낸다.
- **로컬 할당.** 하강 뒤 Rep별(i64, i32, f64, v128)로 liveness를 계산하고 linear scan으로 할당한다. 병렬 move는 `ir.SequentializeMoves`를 일반화해 쓴다. 상수는 사용 지점마다 다시 만든다.
- **예외 정리.** throw 지점마다 살아 있는 소유 값 집합이 다르다. 그래서 liveness 순서의 정리 체인을 만들고, 지점마다 체인의 알맞은 위치로 진입한다. baseline waterfall의 일반화다.
- **interrupt와 스택.** 루프 헤더와 재귀 진입에 `InterruptPoll`을 둔다. 카운트다운 stride 64, 거친 poll 방식은 baseline과 같다. `StackCheck`는 prologue에 둔다.
- **`cur_pc`.** `MayThrow`/`MayRunJS` op 앞에서만 갱신한다. baseline의 `emitUpdateCurPC`와 같다.
- **irreducible CFG.** 작으면 노드 분할, 크면 dispatcher를 쓴다(baseline `emitDispatcher` 포팅).

---

## 8. feedback

- **IC 사이트:** `aot_ic` 64B 엔트리 레이아웃과 사이트 종류(GetField, PutField, GetVar, Instanceof, Call)를 그대로 쓴다.
- **새로 추가 (모두 slow path에서만 기록해 fast path 비용 0):**
  1. **산술/비교 사이트 타입 비트**: int32, double, string, other. 인라인 int fast path가 실패해 헬퍼로 갈 때 기록한다.
  2. **try별 catch 실행 비트.** D3의 O2 선택지에 쓴다.
  3. **사이트 실행 여부.** IC 엔트리가 비어 있으면 그 블록이 미도달이라는 신호로 쓴다. 추가 계측은 없다.
- **IC가 없는 함수**(예: NavierStokes의 `set_bnd`)도 예산을 받도록, 예산 트리거를 IC 수와 분리한다.

---

## 9. baseline 기능 대응표

| baseline 기능 | MIR에서의 형태 | 단계 |
|---|---|---|
| 지원 바이트코드 전체, try/catch/finally, arguments, class, private, for-in/of, closure, top-level await(module) | O0 op + `TermTry` + gosub 복제 | M2 |
| shape IC (4-way, megamorphic sentinel, proto hit + epoch) | `GetPropIC` 하강 템플릿 | M2 |
| Tier 1 지역 타입 추론, unboxed 산술, fused compare+branch | 표현 선택(간이) + 하강 peephole | M2, M5 |
| 배열·TypedArray fast path, `aot_num_elems` | `GetElemIC` 하강 → O2에서 `CheckArrayFast` + `LoadElem` | M2, M4c |
| 문자열 `===`, typeof 리터럴 비교, `charCodeAt` | 하강 템플릿 + `StringEq` | M2, M4a |
| intrinsic (Math, `f_f` cfunc, push/pop, `Function.call`) | O2: `CheckFunction` + `CallCFunc`/전용 op. 한 곳에만 구현 | M4b |
| 호출 ABI, fast ABI, 1~4-way direct call | `Call` 하강, `DirectCall`/`FastCall` + `CheckFunction` | M2, M4b |
| 인라이닝 (깊이 2, ≤64 insts, poly ≤4) | 그래프 접합. 제한은 feedback과 크기 휴리스틱만 남는다 | M4b |
| 생성자 템플릿, escape analysis, dead ctor | scalar replacement + `Virtual` 슬롯 + DCE | M4d |
| loop versioning (hoisting, dense/TA 버전, alias guard, BCE, unbox+rollback, range) | LICM + guard hoisting + 범위 분석 + BCE + 표현 선택. rollback은 deopt로 대체 | M4c |
| gconst, `proto_epoch` | `CheckGConst`/`CheckProtoEpoch` + GVN/LICM | M4a |
| 객체 리터럴 fused 할당 | `NewObjectFromShape` + store 합치기 | M4d |
| interrupt countdown, stack check, `cur_pc` | 동일 정책의 op | M2 |
| 자동 Tier 2 (plain Array, Float64Array, SIMD, unroll, ERG) | MIR 커널 루프 pass. 공개 Tier 2 API는 `ir` 유지 | M6 |
| 캐시 키, `CompilerVersion` 지문 테스트 | `mir-vN` + `QMR1` artifact + 같은 지문 테스트 방식 | M2 |

---

## 10. 단계별 계획

규모 표기: S < M < L < XL (상대값). 모든 단계에 공통으로 적용하는 조건: 기존 parity, fuzz, leak 테스트와 lint가 통과하고, 병합 전에 Octane과 Web Tooling A/B를 5회 이상 번갈아 측정한다.

### M0. 측정과 스파이크 (M)

결론이 바뀔 수 있는 질문만 측정한다. 산출물은 `docs/research/mir-milestones.md`와 이 문서의 결정 갱신이다.

- **E1 상한.** Richards, DeltaBlue, RayTrace hot 함수에서 같은 receiver의 중복 shape/epoch 검사와 불필요한 RC를 제거한 버전을 디버그 플래그로 만든다. 측정 전용이고 건전하지 않아도 된다. M4 성능 목표를 이 숫자로 정한다.
- **E2' baseline deopt stress.** 손으로 만든 상태 몇 개로는 go/no-go 근거가 약하다. baseline은 명령어 경계마다 슬롯과 Wasm 로컬의 대응이 자명하므로, baseline에 `DeoptIf(random)`을 넣고 `qjs_rt_deopt_resume`(§6.2, `OP_init_ctor` 패치 포함)으로 재개한다.
  - MIR 없이 전체 parity, fuzz, leak 코퍼스로 헬퍼를 검증한다: var_ref, gosub, iterator, derived ctor, `arguments`, interrupt.
  - 재개 비용(µs)을 잰다.
  - 부수 성과: loopver의 rollback 복사를 실제 deopt로 바꾸면 MIR 전에 첫 성능 성과가 나온다.
- **E3 상태 크기와 코드 크기.** E2'의 baseline 구현으로 **실측**한다:
  - guard 후보 지점별 살아 있는 슬롯 수
  - 공유 후 상태 수
  - spill 코드 바이트
- **E4 컴파일 시간 분해.** baseline Go 코드 생성과 Cranelift 시간을 Web Tooling 번들과 cold start에서 나눠 잰다. O0 예산의 기준이 된다.
- **E5 예외 빈도.** 벤치마크별 catch 실행 횟수를 센다. D3의 O2 선택지와 O0 catch 컴파일 우선순위를 정한다.
- **E6 성능 절벽.** 현재 Tier 1.5 guard 실패와 loopver fallback 진입이 정상 상태에서 얼마나 자주 일어나는지(Octane, Web Tooling), 그리고 루프 본문의 인터프리터 대 Tier 1 속도비를 잰다.
- **E7 exit 인코딩 비용.** §6.1의 세 안을 E2' 구현 위에서 Cranelift 시간과 코드 크기로 비교한다.
- **go/no-go 판단:**
  - E2'가 실패하면 D2를 재검토한다(대안: O0 resume 진입점).
  - E1 상한이 작으면(Octane geomean +5% 미만) M4 목표를 유지보수성 위주로 바꾸고 범위를 줄인다.
  - E6 절벽이 크면 루프 헤더 한정 O0 OSR 진입을 M4c에 넣는다.

### M1. 공용 기반 추출 (M)

동작 변화 없이 baseline에서 공유 부품을 꺼낸다.

- `rtabi`: 런타임 import 목록, ABI 검증, IC 레이아웃
- `wasmmod`: 모듈 조립, 공용 헬퍼
- `mir`의 CFG 유틸: `ir`의 dom, loops, moves, finalize를 일반화

**종료 조건:** `TestCompilerVersionMatchesCodegenFingerprint`의 **digest가 바뀌지 않는다.** baseline과 Tier 2가 낸 바이트가 동일하다는 뜻이다.

### M2. MIR 핵심과 generic 파이프라인 (L, 부분 opcode)

검토 반영: 전체 opcode를 갖춘 O0를 성과 없이 먼저 끝내는 대신, **opcode 일부로 시작**한다. 미지원 op가 있는 함수는 함수 단위로 거절하고 baseline이 맡는다. 전체 opcode 커버리지는 M5에서 요구한다.

- `mir` 자료구조, op 테이블, verifier, printer, pass 관리자
- builder: 먼저 Octane과 Web Tooling의 hot 함수가 쓰는 바이트코드 집합(실행 가중 커버리지로 우선순위), frame state 기록(이 단계에서는 소비자 없음)
- `TermTry`, RC pass, `VerifyOwnership`
- 하강, 로컬 할당, 구조화, 방출, 정리 체인
- 캐시 artifact `QMR1`, `mir-v1` 지문 테스트
- 진입: 내부 옵션과 `QNGG_AOT_MIR=o0`. 기본값은 바꾸지 않는다.

**종료 조건:**
1. `TestBaselineQuickJSSuites`, `TestBaselineTestdataParity`, `TestBaselineOctaneParityAndGCLeak`, `FuzzBaselineDifferential`(시간 제한 실행), tier-up, snapshot, interrupt 테스트가 **MIR 모드로 전부 통과**한다(미지원 함수는 baseline).
2. **실행 가중 커버리지**(실행 시간 기준으로 MIR가 맡은 비율)를 Octane과 Web Tooling에서 보고한다.
3. 성능과 컴파일 시간을 측정해 기록한다. 이 단계에서는 동등성을 요구하지 않는다.

### M3. deopt 런타임 (L)

- exit 하강(M0 E7에서 정한 인코딩), 사이트 카운터와 무효화 정책. C 헬퍼(§6.2, §6.3)는 M0 E2'에서 이미 검증된 것을 쓴다.
- **deopt stress 모드** `QNGG_MIR_DEOPT_STRESS=<seed>`: O0의 모든 frame state 지점에 인위적인 `DeoptIf(random)`를 넣는다.
- 구현(2026-12): 인코딩은 guard마다 인라인 packed spill(값이 있는 슬롯만 저장, 나머지는 `memory.fill`로 0xff, 빌린 슬롯 목록과 해제할 참조 목록을 버퍼 뒤에 둠) + 함수당 공용 exit. stress 모드는 별도 변수 없이 `QNGG_AOT_MIR=o0`와 `QNGG_AOT_DEOPT_STRESS`를 함께 쓴다. MIR이 거부한 함수는 baseline stress 사이트를 받는다. 직접 재개: dispatch로 들어온 호출은 헬퍼가 상태를 `qjs_deopt_pending`에 옮기고 sentinel(`JS_TAG_CATCH_OFFSET`)을 반환하며, 호출한 `JS_CallInternal`이 자기 프레임에서 이어 실행한다. AOT→AOT 직접 호출(`$call0..3`/`$callN`)과 fast ABI는 예전처럼 중첩 재개하고 호출자는 결과를 받는다. 카운터는 `qjs_rt_deopt_resume`이 (bytecode, pc)별로 센다(`aot/deopt_sites.go`). 재컴파일해도 같은 키가 유지된다. 무효화 정책은 M4로 넘긴다.

**종료 조건:**
1. M2의 모든 parity 테스트가 stress 모드(여러 seed)와 leak check에서 통과한다.
2. 재개 지점에서 `Error.stack`과 interrupt 의미가 인터프리터와 같다.

### M4. O2: Tier 1.5 대체 (XL, 네 갈래)

| 하위 단계 | 내용 | 목표 워크로드 |
|---|---|---|
| M4a | speculation 하강(shape, gconst, epoch, tag), GVN, DCE, 미도달 블록 `Deopt`, int32/f64 표현 선택과 overflow deopt | Richards, DeltaBlue |
| M4b | direct/poly/fast 호출, intrinsic, 그래프 접합 인라이닝, lazy 인라인 프레임(D9) | DeltaBlue, Richards, EarleyBoyer |
| M4c | LICM + guard hoisting, 범위 분석 + BCE, 배열 fast path, `aot_num_elems` | NavierStokes, Crypto |
| M4d | scalar replacement, `Virtual` 슬롯, 생성자 템플릿, fused 리터럴 | RayTrace |

각 하위 단계는 `QNGG_AOT_MIR=o2`로 따로 병합한다. 이때 Tier 1은 baseline 그대로 두고, O2의 fallback 슬롯에 baseline Tier 1이 들어간다.

**숨은 결합:** M4에서는 feedback을 baseline Tier 1이 기록하므로, MIR builder가 baseline의 IC 사이트 번호(`cfg.go:568`, `1255`, `1330`)와 gosub 복제 순서를 그대로 재현해야 한다. 두 번호 체계를 교차 검증하는 테스트를 M4a 종료 조건에 넣는다.

**기본값 전환 조건 (Tier 1.5 → O2):**
1. Octane 스위트마다 Tier 1.5 대비 −2% 이내이고, geomean은 E1에서 정한 목표 이상(가설: +10%). 벽시계 ±2%는 잡음에 묻히기 쉬우므로 **명령어 수(icount)**를 함께 본다.
2. Web Tooling geomean이 느려지지 않는다.
3. O2 코드 크기는 Tier 1.5 대비 +30% 이하, Cranelift 시간은 +25% 이하.
4. Tier 1.5 기능 테스트(`speculate_*_test.go`)의 통계 단언(인라인된 사이트, unbox된 필드, 가상화된 객체 등)이 MIR 통계로 옮겨져 통과한다.

**이 시점이 1차 완료 지점이다.** baseline은 Tier 1으로만 남고, Tier 1.5 코드(speculate, inline, escape, loopver, ctor_inline, 약 18k줄)를 삭제할 수 있다. 남은 baseline은 emitter 하나짜리 약 18k줄이 되어 §1.1의 중복 문제가 대부분 사라진다.

### M4.5. 결정 지점

M5~M7(O0가 Tier 1 대체, baseline 삭제)의 착수를 여기서 확정한다.
- 근거 데이터: M2/M4의 MIR 컴파일 시간, 남은 baseline의 유지보수 비용, M5 게이트(컴파일 시간 1.1배)를 만족할 가능성.
- 주요 엔진(V8, SpiderMonkey)도 baseline 계층은 템플릿 방식으로 따로 유지한다는 점을 감안한다. 최종 목표(baseline 삭제)는 유지하되, 데이터가 나쁘면 순서를 미룬다.
- M6(자동 Tier 2 통합)는 M5와 독립이므로 이 결정과 무관하게 M4 직후에 진행할 수 있다.

- **M4 결과 데이터 (2026-12-12):**
  - O2 성능: 정책 모드 Tier 1.5와 동등(1.001), O2가 가능한 함수를 모두 맡으면 1.013. baseline 삭제에는 후자가 기준이다.
  - O2-everywhere의 남은 격차: Crypto `am3`(재컴파일 뒤 루프 본문의 일반 배열 헬퍼), Tier 1.5가 inline하는 함수(fast-ABI O2 호출자로의 inline 미구현, 끄면 DeltaBlue 2.04배), 코드 크기(chai 4배, uglify 2.2배: Tier 1.5가 설치하지 않을 함수까지 컴파일, 재컴파일, guard exit ~150 B).
  - O0 성능(M2c): Tier 1(spec off) 대비 Octane 1.26, WT 0.98, Crypto 6.2(loop versioning 없음). Go 쪽 컴파일 시간 1.68배.
  - escape analysis(M4d)는 측정 가능한 이득 없음: 대부분의 할당이 inline되지 않은 호출로 escape.
  - 정확성: 4개 모드(기본, o0, o2, o2-all), deopt stress(O0/O2), WebTooling 모두 통과. 과정에서 기존 Tier 1.5 버그(재시작 시 effect 중복, v0.3.0~v0.9.0)를 발견해 수정.

### M5. O0가 Tier 1을 대체 (L, 기본값 전환 구현)

**M5d 결정(2026-12-12).** 일반 함수는 모두 O0로 먼저 컴파일하고, 재컴파일에는 **O2 정책 모드**를 쓴다. M5b에서 O0가 Tier 1 코퍼스 전체를 처리했고 M5c의 speculation 없는 실행과 M5a의 컴파일 시간이 전환 기준 안에 들었다. M4j에서 정책 모드의 16개 실행 시간비 기하평균은 0.981, ALL은 0.989~1.008이었다. ALL의 RayTrace 개선과 모듈 크기 감소에도 불구하고 [실제 배치](research/mir-milestones.md#m4j--o2-everywhere의-raytrace-컴파일-비용)에서는 가장 큰 두 함수까지 Tier 1.5가 맡았다. 따라서 이 측정으로 Tier 1.5를 제거했을 때의 성능을 보장할 수 없다. 정책이 넘긴 함수에는 Tier 1.5를 유지한다. M4의 완전 대체와 M7의 삭제는 별도 검증이 필요하다.

한 릴리스 동안 `aot.WithLegacyBaseline()` 또는 두 설정 구조체의 `LegacyBaseline`으로 기존 컴파일러를 선택할 수 있다. 프로세스 전체는 `QNGG_AOT_MIR=off` 또는 `baseline`으로 되돌린다. `o0`과 `o2`는 해당 단계만 MIR로 바꾸는 기존 비교 모드다. 자동 Tier 2는 그대로다.

- **전체 opcode 커버리지:** M2에서 남긴 미지원 op를 모두 채운다.
- **O0 성능 동등성 확보:** 간이 표현 선택, unboxed 산술 fast path, borrow 추론, fast ABI/direct call, IC fast path.
- **컴파일 시간 동등성:** Go + Cranelift 합계가 baseline 대비 1.1배 이하. 측정은 Web Tooling 번들 전체와 `BenchmarkColdStart`.
- **전환 조건:**
  1. 위 성능(Tier 1 단독 모드, speculation 끔)이 Octane과 Web Tooling에서 −3% 이내.
  2. 컴파일 시간 조건 충족.
  3. 모든 테스트 통과.
- **기본값을 O0로 바꾸고, 한 릴리스 동안 `aot.WithLegacyBaseline()` 탈출구를 둔다.**

### M6. 자동 Tier 2 통합 (L)

- `unit`이 추론한 숫자 SSA에서 배열 매개변수가 있는 커널을 `mir/kernel`로 가져온다. 일반 함수의 IC 피드백이나 O2 재컴파일을 기다리지 않는다.
- `OpCheckNumElems`·`OpCheckFloat64Array`가 확인한 저장소를 `OpLoadElemF64`·`OpStoreElemF64`가 사용한다. plain Array의 인덱스 범위는 MIR의 지배 관계와 자연 루프에서 구해 호출 트리 전체의 진입 검사로 내린다.
- **Q7 결정.** MIR 루프를 `ir`로 하강한다. 블록과 phi 순서를 보존해 MIR 루프 정보를 넘기면 `wasmgen`의 SIMD128과 4배 unroll이 공개 API와 같은 별칭 검사, 정수 정밀도 검사, 나머지 반복 처리를 쓴다. 두 경로의 0-ULP 조건을 한 곳에서 관리하며 공개 API는 그대로 둔다.
- **종료 조건:** `BenchmarkCompute`, `BenchmarkSIMDTypedArray`, `BenchmarkSIMDKernels`, NavierStokes가 −2% 이내.

### M7. baseline 삭제 (완료)

**조건:**
1. MIR가 기본값인 채로 한 릴리스가 지났다.
2. baseline에서만 통과하는 테스트가 0개다.
3. `WithLegacyBaseline` 사용 보고가 없다.

**작업:** `aot/internal/baseline`(약 36k줄 + 테스트 6.9k줄)을 삭제하고, 캐시 버전을 올리고, `docs/aot.md`를 다시 쓴다.

### M8 이후 (선택)

- OSR 진입: 한 번만 호출되는 함수(top-level)의 hot 루프
- lazy deopt: 호출에서 돌아온 직후 무효화 플래그를 검사하고 `ResumeAfter`로 탈출해, 사용 시점 검사를 더 줄인다
- O2에서 catch 컴파일 자동 전환
- feedback 정교화(인자 타입, 반환 타입)

### 전환 기간 운영 규칙 (M7에서 종료)

- **M2 착수부터 baseline은 기능 동결한다.** 버그 수정만 받고, 새 성능 작업은 MIR에 한다.
- 두 컴파일러가 같은 테스트 코퍼스를 쓰도록, 테스트는 백엔드를 매개변수로 받게 바꾼다(M2에서 한 번에 한다).
- 각 단계마다 `docs/aot.md`의 "현재 기본 경로" 표를 갱신한다.

---

## 11. 검증 전략

| 장치 | 목적 | 도입 |
|---|---|---|
| `mir.Verify` (모든 pass 뒤) | SSA, 타입/Rep, frame state, `TermTry` 규칙 | M2 |
| `VerifyOwnership` | 정상, 예외, deopt 경로의 RC 균형 | M2 |
| 기존 parity, Octane leak, QuickJS 테스트 스위트 | 의미 동등성 | M2 (백엔드 매개변수화) |
| `FuzzBaselineDifferential`(12개 시나리오), `FuzzDifferential`, `FuzzCompileMutated` | 무작위 동등성 | M2 |
| baseline deopt stress (E2') | MIR 없이 재개 헬퍼를 전체 코퍼스로 검증 | M0 |
| deopt stress 모드 | 모든 재개 지점의 상태 재구성 | M3 |
| 인위적 feedback 오염 (feedback을 무작위로 바꿔 O2 컴파일) | speculation 실패 경로 | M4 |
| pass mutation 테스트 (guard 하나를 지우면 테스트가 실패해야 함) | 테스트가 실제로 잡는지 확인 | M4 |
| 지문 테스트 (`mir-vN`) | 캐시 무효화 누락 방지 | M2 |
| `seamtest`, irinterp 오라클 | Tier 2 통합 | M6 |

## 12. 성능·컴파일 시간 게이트 기준값

현재 숫자는 `benchmarks/README.md`의 v0.9.0 측정값이다(NavierStokes는 plain-Array Tier 2 반영 후 ~2.41 ms).

| 항목 | 현재 (Tier 1/1.5) | M4 전환 조건 | M5 전환 조건 |
|---|---|---|---|
| Octane 스위트별 | Richards 460 µs, DeltaBlue 852 µs, Crypto 6.69 ms, RayTrace 7.09 ms, EarleyBoyer 25.3 ms, RegExp 14.4 ms, Splay 672 µs, NavierStokes ~2.41 ms | 스위트마다 −2% 이내, geomean ≥ E1 목표 | Tier 1 단독 대비 −3% 이내 |
| Web Tooling geomean | aot 1.45× QuickJS-NG | 느려지지 않음 | −3% 이내 |
| 코드 크기 / Cranelift 시간 | E4에서 측정 | +30% / +25% 이하 | 1.1× 이하 |
| cold start (`BenchmarkColdStart` aot) | marked memcache 10.6 ms | 변화 없음 | 1.1× 이하 |

## 13. 위험과 대응

| 위험 | 영향 | 대응 |
|---|---|---|
| deopt 상태 재구성 버그 | 조용히 틀린 결과가 나온다 | stress 모드, 무작위 feedback, leak check, C 단위 테스트. 상태 종류(SlotKind)는 늘릴 때마다 테스트를 의무화한다 |
| 코드 크기와 컴파일 시간 (roadmap §4.2) | cold start 악화 | §6.5의 축소 수단, E3/E4로 사전 측정, M4/M5 게이트 |
| RC 누수나 이중 해제 | 메모리 오류 | `VerifyOwnership`, `WithLeakCheck`, refcount fuzz |
| 끌어올린 epoch guard와 객체 해제 | 해제된 prototype을 사용할 수 있다 | D10의 두 갈래 규칙: prototype 변이는 효과 모델로, 주소 재사용은 anchor keepalive로 막는다. `Alloc`도 `MayRelease`로 본다 |
| deopt 후 성능 절벽 | 한 번 호출되는 긴 루프가 지금보다 느려질 수 있다 | M0 E6 측정, 필요하면 루프 헤더 O0 OSR 진입 |
| 재컴파일로 인한 코드 메모리 증가 | store당 메모리 증가 | 재컴파일 총량 상한, table 슬롯 회수(§6.4) |
| 깊은 재귀 중 deopt | 인터프리터 프레임이 더 무거워 스택 한도에 먼저 닿는다 | resume 헬퍼에서 스택 검사, 재귀 테스트. 인터프리터와 같은 `RangeError`를 낸다 |
| 이전 기간에 두 컴파일러를 유지보수 | 비용 증가, 동작 차이 | baseline 기능 동결, 테스트 매개변수화, M4 이후 Tier 1.5 코드 즉시 삭제 |
| 범위가 XL | 중간에 멈출 수 있다 | M4 정지점 자체로 가치가 있게 설계했다(Tier 1.5 삭제 + 성능). M0 go/no-go |

## 14. 미결 질문 (M0에서 결정)

- **Q1.** deopt exit 인코딩: §6.1의 (i) 공용 블록 + `br_table`, (ii) 데이터 테이블, (iii) cold stub 함수로 `return_call` 중 무엇인가. M0 E7로 정한다.
- **Q2.** high/low op을 한 자료구조에 둘지(D8), 별도 LIR을 둘지. O0 컴파일 속도에 미치는 영향을 E4 뒤에 본다.
- **Q3.** O0가 전체 MIR builder를 거칠지, 간소화된 빠른 경로를 둘지.
- **Q4.** 산술 feedback 비용. slow path 기록만으로 충분한지 E1과 함께 본다.
- **Q5.** O2에서 catch를 기본으로 컴파일할지 deopt로 둘지. E5 결과로 정한다.
- **Q6.** (답 후보 있음, D10) epoch이 보호하는 것을 prototype 변이와 해제 후 주소 재사용으로 나누고, 후자는 anchor keepalive로 막는다. M4a에서 테스트로 확정한다.
- **Q7.** M6에서 결정했다. MIR 루프를 `ir`로 하강해 `wasmgen`의 SIMD와 unroll을 재사용한다(§10 M6).

## 부록 A. 조사 근거

- baseline 인벤토리: 진입점과 옵션(`compile.go:23-78`), 함수 종류 거절(`cfg.go:118`), 지원 op 목록(`isSupportedOp`, `cfg.go:154`), 프레임과 RC 모델(`compile.go:207-1100`), 4가지 speculation 실패 메커니즘(`speculate.go:430-619`, `inline_emit.go:782-860`, `loopver_emit.go:225-262`, `aot/speculate_gconst.go`).
- Tier 2 IR: 동결된 계약(`ir/ir.go:5-10`), 37개 op, `TermBail`은 코드만 가짐(`ir.go:354-407`), pass 관리자 없음, 최적화는 방출 중에 수행(`wasmgen/func.go`, `simd.go`, `unroll.go`, `erg.go`).
- 런타임: dispatch 훅(`quickjs.patch:1027-1034`), `qjs_aot_dispatch`(`aot_rt_abi.c:643-706`), generator resume 경로(`quickjs.c:18267-18287`), `async_func_init` 레이아웃(`quickjs.c:21336-21376`), 켜진 Wasm 기능(`wasm.go:140-154`: bulk memory, tail call, SIMD; 예외·GC·stack switching 없음).
- 이전 결정: 삭제된 `perf-v2-roadmap.md` §4.2(함수 중간 deopt 기각)와 그에 대한 이 문서의 답(§6.5).
- fable 검토에서 확인한 QuickJS 사실: `OP_init_ctor`의 `func_obj` 사용(`quickjs.c:18837`), 진입 poll이 generator 분기보다 앞(`quickjs.c:18263-18267`), 인터프리터 `sf->var_refs[]`는 약한 포인터(`quickjs.c:7083-7085`), for-of unwinding의 `JS_IteratorClose`(`quickjs.c:21114-21125`), 생성자 반환 후처리(`quickjs.c:21285-21290`).
