# Gates: G4AD Market History Depth Probe

Scope: 토스 production과 키움 mock이 일봉·1분봉을 언제부터 주는지 재는 읽기 전용 명령을 추가한다. 토스 자격증명은 macOS Keychain에서 읽는다. 결과는 stdout JSON 한 건이며 저장하지 않는다. 이 측정은 시장 데이터 수집기를 만들기 전에 어느 제공자로 몇 년치를 받을 수 있는지 판단하는 근거다.

토스 기준 명세는 [G4AB](g4ab-toss-candle-contract.md)와 같은 Open API 1.2.32, 키움은 [G4AA](g4aa-kiwoom-mock-candle-capture.md)와 같은 `ka10081`(일봉)·`ka10080`(분봉)이다. 명세 사본과 공식 예제는 저장소에 두지 않고 테스트 값은 직접 만든 합성 값이다.

## Contract

- 명령은 `market-history-depth -provider toss|kiwoom-mock -symbol S -interval 1d|1m`이다. 인자가 틀리면 Keychain을 읽기 전에 거절한다. 키움 mock은 기존 6자리 국내 코드 검증을 그대로 쓰고, 토스는 `ValidateCandleHistoryRequest`로 `AAPL`·`BRK.B` 같은 미국 티커(영문·숫자·`.`·`-`, 20자 이하)도 받는다. 전체 실행은 3분으로 제한한다.
- 토스 Keychain 항목은 서비스 `com.omni-folio.toss.readonly.v1`, 계정 `credentials`다. 암호는 `schema_version`(`toss-read.v1`), `client_id`, `client_secret`, `alias_key_base64` 네 필드만 가진 JSON이며 8 KiB 이하다. 중복 키, 뒤따르는 값, 공백뿐이거나 1,024바이트를 넘거나 제어문자가 든 ID·secret, 32바이트 표준 Base64가 아닌 alias를 거절한다. 오류는 `invalid_credentials` 분류만 남긴다.
- Keychain 읽기는 키움과 토스가 `providers/keychain`의 같은 코드를 쓴다. `/usr/bin/security find-generic-password -s <service> -a credentials -w`만 실행하고, stderr는 버리고, 출력 상한을 넘으면 프로세스를 끝낸다. 실패는 항목 이름이 없는 고정 문구로 바꾸며 읽은 원문은 decode 뒤 지운다.
- 토스 탐색은 `GET /api/v1/candles`에 `count=1`, `adjusted=true`, 포함(inclusive) cursor `before`를 보낸다. 시각 T의 페이지가 비어 있지 않다는 것은 가장 오래된 봉이 T 이하라는 뜻이므로, 1970-01-01 00:00 KST부터 최신 봉까지 초 단위로 이분 탐색한다. 마지막에 `before`=찾은 봉, `count=2`로 한 번 더 물어 그 봉 하나만 와야 끝낸다. 탐색 중 빈 답이 거짓이었다면 더 오래된 봉이 함께 와서 `inconsistent_history`로 거절된다. 실행 한 번에 최대 40회 안팎을 요청한다.
- 키움 mock 탐색은 `base_dt`를 날짜 단위로 이분 탐색하고 각 날짜의 첫 페이지만 읽는다. 기준일 다음 날 이후의 행이 오면 `base_date_ignored`, 행이 최신순이 아니면 `invalid_candle_order`, 빈 페이지에 연속 표시가 있으면 `invalid_pagination`으로 거절한다. 연속 표시(`cont-yn`) 하나만 믿고 끝내지 않는다. 탐색은 항상 "앞날은 비어 있고 이날은 봉이 있는" 첫 날짜에서 끝나며, 그 날짜의 첫 페이지 마지막 행이 가장 오래된 봉이다. 그 페이지에 앞날의 행이 있으면 탐색 중 빈 답이 거짓이었으므로 `inconsistent_history`, 그 날짜의 분봉만으로 한 페이지가 넘치면 `pagination_limit`으로 거절한다. 실행 한 번에 20회 안팎을 요청한다.
- 응답이 탐색 가정과 어긋나면 결과를 내지 않는다. 토스는 봉이 cursor보다 늦거나, 두 행 이상이거나, 통화가 KRW·USD가 아니거나 최신 봉과 다르거나, 빈 cursor 아래에서 봉이 다시 나오면 거절한다.
- 토스는 실행마다 새 토큰을 발급하며, 명세상 새 토큰은 같은 client ID의 이전 토큰을 무효화한다. 같은 client ID를 쓰는 다른 프로그램이 있으면 그 연결이 끊긴다. 키움 mock 토큰 정책은 기존 G4AA와 같다.
- 요청 간격은 프로세스 안에서 1초 이상이다. 토스는 실제 rate limit을 모르므로 키움 mock과 같은 프로세스 pacer를 콜백(`Wait`)으로 쓴다. 다른 프로세스와는 간격을 공유하지 않는다.
- 출력 JSON은 `schema_version=market-history-depth.v1`, `provider`, `environment`(`production`|`mock`), `symbol`, `interval`, `newest`·`oldest`(`provider_time` 원문, `at` UTC), `oldest_at_search_floor`, `search_floor`, `requests`, `fetch_started_at`, `fetched_at`, `at_basis`다. `at_basis`는 토스가 `provider_offset`(응답의 offset 사용), 키움이 `assumed_asia_seoul`(offset이 없어 서울 시각으로 가정)이다.
- `oldest_at_search_floor=true`이면 1970-01-01 이전에도 봉이 있어 실제 시작을 모른다. 그때 `oldest`는 탐색 바닥에서 본 봉일 뿐이다.
- 결과는 조회 시점의 관찰이다. 제공자가 보관 기간을 바꾸거나 수정주가 계열이 원주가 계열과 다른 기간을 줄 수 있다.

## Checks

- [x] G4AD1: 두 제공자의 이분 탐색, 탐색 바닥, 응답 불일치 거절, 입력 검증, Keychain 고정 명령과 자격증명 decode가 합성 응답에서 계약대로 동작한다.
  CHECK: cd services/core && go test -count=1 -run 'HistoryDepth|Credentials|Keychain|MockReadPacerWait' ./internal/providers/...
  EXPECT: /ok/
  EVIDENCE: 2026-12-05 KST PASS. 토스 일봉(2001→2026, 40회 이하)·미국 1분봉(`BRK.B`, -05:00)·탐색 바닥, 키움 일봉(1985→2030, 20회 이하)·분봉·연속 헤더 누락·서울 날짜 시작을 확인했다. 거짓 빈 답은 두 제공자 모두 `inconsistent_history`로 실패했다. 잘못된 자격증명 19가지와 Keychain 고정 명령·실패·출력 초과·취소를 확인했다. 핵심 검사를 바꾼 mutation 89건(아래 세 검사 포함)을 테스트가 모두 잡았다.

- [x] G4AD2: CLI가 토스와 키움 mock 결과를 같은 JSON으로 내고, 잘못된 인자를 Keychain 읽기 전에 거절하며, 실패에 secret이 섞이지 않는다.
  CHECK: cd services/core && go test -count=1 -run 'MarketHistoryDepth' ./internal/modules/marketdata/internal/adapters/cli/
  EXPECT: /ok/
  EVIDENCE: 2026-12-05 KST PASS. 두 제공자의 JSON 필드, 토스 요청이 pacer를 거치는 것, 잘못된 인자 9가지가 Keychain 읽기 전에 거절되는 것을 확인했다. Keychain 실패·잘못된 기록·제공자 500·뒤로 가는 시계에서 stdout이 비고 오류에 secret이 없었다.

- [x] G4AD3: module adapter는 `providers/toss`를 import할 수 있지만 `ReadSecret`·`DecodeCredentials`·`NewClient`는 provider·CLI adapter와 composition에서만 쓸 수 있다.
  CHECK: cd services/core && go test -count=1 ./internal/architecture/
  EXPECT: /ok/
  EVIDENCE: 2026-12-05 KST PASS. `ReadSecret`·`DecodeCredentials`·`NewClient`를 HTTP adapter에서 쓰면 각각 거절된다. 전체 `make check CORE_TEST_PACKAGES='-timeout=30m ./...'`도 로컬에서 통과했다(Go 48개 패키지, `flutter analyze`, Flutter 508개, research Python 83개, JSON 계약 49개).

- [ ] G4AD4: 실제 깊이 측정. 005930과 AAPL의 일봉·1분봉을 토스에서, 005930의 일봉·1분봉을 키움 mock에서 잰다.
  CHECK: 사용자가 Keychain 항목을 등록한 뒤 README의 명령을 실행한다.
  EXPECT: 각 실행이 JSON 한 건을 낸다.
  EVIDENCE: 2026-12-05 KST에 `security find-generic-password`(비밀 출력 없이 존재만 확인)가 두 항목 모두 exit 44(항목 없음)를 반환했다. 실제 측정은 사용자 등록 뒤로 남긴다.

이 leaf의 통과는 합성 근거일 뿐이다. 탐색은 봉이 없는 시점의 조회에 제공자가 200과 빈 목록으로 답한다고 가정한다. 실제 제공자가 그때 400 같은 오류를 주면 모든 실행이 오류로 끝난다(조용히 틀리지는 않는다). 실제 보관 기간, 실제 rate limit, 토스 미국 종목 1분봉의 실제 범위, 키움 mock 서버 데이터가 운영 서버와 같은지, 수정주가 계열(`adjusted=true`, 수정주가 구분 1)의 시작이 원주가 계열과 같은지는 관찰하지 않았다. 가장 오래된 봉 이후의 중간 공백은 이 탐색으로 알 수 없다.
