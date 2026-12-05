# Gates: G4AB Toss Candle Contract

Scope: 자격증명, 실제 토스 호출, CLI·route·persistence 없이 토스증권 Open API의 OAuth 토큰, GET transport, 오류 분류와 캔들 정규화를 합성 응답으로 증명한다. 토스는 계획상 두 번째 읽기 전용 공급자이고, 결과는 키움과 같은 `MarketDataSeries` 형태다.

기준 명세는 토스증권 Open API `info.version` 1.2.32다. 2026-12-04 KST에 공개 [OpenAPI](https://openapi.tossinvest.com/openapi-docs/latest/openapi.json)도 같은 버전이었고, 이 leaf가 쓰는 토큰·캔들 경로와 스키마가 같았다. 명세 사본과 공식 예제는 저장소에 두지 않으며 테스트 값은 직접 만든 합성 값이다.

## Contract

- 패키지는 `services/core/internal/providers/toss`다. `NewClient(Config)`는 자격증명을 `Config`(client ID·secret·alias key, 선택적 transport·clock)로만 받는다. alias key는 [G4AC](g4ac-toss-account-snapshot-contract.md)의 계좌 alias에 쓴다. 이 leaf는 Keychain, 환경변수, CLI, HTTP route, scheduler에 연결하지 않는다. Keychain 읽기와 깊이 측정 CLI는 [G4AD](g4ad-market-history-depth.md)가 더한다.
- 토큰: `POST https://openapi.tossinvest.com/oauth2/token`에 form-urlencoded `grant_type=client_credentials`, `client_id`, `client_secret`을 보낸다. `token_type`은 Bearer, `access_token`은 8 KiB 이하 b64token 문자, `expires_in`은 1초~31일이어야 한다. 만료는 요청 시작 시각 기준이고 30초 여유 전까지 재사용한다. 토스는 재발급할 때 이전 token을 무효로 하므로 client ID마다 `Client` 하나를 공유해야 한다.
- 전송: 고정 host의 GET만 쓰고 redirect를 따르지 않는다. 호출별 제한은 10초, 응답은 1 MiB까지다. 401이면 같은 token일 때만 무효화하고 한 번 재발급해 다시 시도한다. 400·403·404·429·5xx와 그 밖의 상태는 재시도하지 않고 `TossError{Kind, Operation, HTTPStatus, ProviderCode}`로 돌려준다. `ProviderCode`는 소문자·숫자·`_`·`-` 64자 이하인 code만 남긴다. 제공자 message, requestId, data, 헤더는 버린다.
- 응답: 성공 envelope에는 null이 아닌 `result`가 있어야 하고 뒤에 다른 JSON이 오면 안 된다. 알 수 없는 필드는 허용한다.
- 캔들: 6자리 숫자 KRX 종목과 `1d`·`1m`만 받는다. `count=200`, `adjusted=true`로 요청하고 결과는 `provider_adjusted`, `XKRX`, `Asia/Seoul`이다. `XKRX`는 종목 코드가 상장된 시장을 뜻한다. 토스 명세는 캔들이 KRX 체결만 모으는지 KRX+NXT 통합인지 밝히지 않으므로 체결 집계 범위는 주장하지 않는다. 1분봉에 장 시간 검사가 없어 통합이라면 NXT 프리·애프터마켓 봉도 들어온다. `nextBefore`를 그대로 `before`로 돌려보낸다. page 안의 봉은 엄격한 내림차순이고 보낸 `before` 이하여야 한다. cursor 위치의 봉을 이미 받았다면 다음 page는 그 봉으로 시작해야 하고, 아니면 사이 봉이 빠졌을 수 있어 거절한다. inclusive cursor로 생기는 겹침은 값이 같을 때만 합치고 다르면 거절한다. `nextBefore`는 page의 가장 오래된 봉 이하이면서 보낸 `before`보다 엄격히 일러야 한다. 고유 봉이 500개가 되면 멈추고 최신 500개를 오름차순으로 돌려준다. 8 page 안에 끝나지 않거나, 빈 page에 cursor가 있으면 거절한다. 빈 첫 page는 `ErrMarketDataNotFound`다.
- 봉 값: 시각은 offset이 있는 RFC3339여야 하고 초 미만 값은 받지 않는다. 일봉은 Asia/Seoul 자정, 1분봉은 0초여야 한다. 가격·거래량은 부호 접두사·자릿수 구분·지수 표기가 없는 30자 이하 decimal 문자열이어야 하며 canonical decimal로 바뀐다. 가격은 양수, 거래량은 0 이상이고 OHLC 범위를 지켜야 한다. 봉의 `currency`는 `KRW`여야 한다.
- `At`은 제공자 시각 라벨을 UTC로 바꾼 값이다. 토스 명세상 1분봉 라벨은 봉 종료 시각(`[t-1분, t)`)이고 일봉은 현지 자정이다. 이 leaf는 라벨을 봉 시작으로 옮기지 않고, 마지막 봉이 완료됐는지도 판단하지 않는다. 토스는 instrument ID를 주지 않으므로 `InstrumentID`와 `Currency`는 둘 다 비워 둔다.

## Checks

- [x] G4AB1: 토큰 재사용·만료 여유·401 1회 재발급, 오류 분류, redaction, 크기·네트워크·시간 초과 경계가 합성 transport에서 계약대로 동작한다.
  CHECK: cd services/core && go test -run '^TestToss' -count=1 -v ./internal/providers/toss/
  EXPECT: /PASS/
  EVIDENCE: 2026-12-04 KST PASS. 401 두 번이면 `unauthorized`로 끝나고 캐시한 token을 지웠다. 토큰 수명은 응답이 늦어도 요청 시작 시각부터 셌고, 이전 token의 401은 새로 받은 token을 지우지 않았다. 400·403·404·429·5xx·418·302는 재시도 없이 분류됐다. 오류 문자열에 secret, token, requestId, 제공자 message, 계좌번호가 없었다.

- [x] G4AB2: 캔들 페이지·겹침·충돌·cursor 진행·500봉 상한·8 page 상한, 시각·decimal·OHLC·통화 검증이 fail-closed다.
  CHECK: cd services/core && go test -run '^TestTossCandles|^TestToss(Daily|Minute)' -count=1 -v ./internal/providers/toss/
  EXPECT: /PASS/
  EVIDENCE: 2026-12-04 KST PASS. 잘못된 page 32가지가 부분 결과 없이 거절됐다. 여기에는 cursor 봉이 빠진 다음 page와 빈 다음 page가 들어 있다. 핵심 검사 31곳을 일부러 바꾼 mutation을 모두 테스트가 잡았다. 처음 23곳에 독립 리뷰가 찾은 미검증 검사 8곳(초 단위, OHLC 두 경계, cursor 겹침 두 경우, 토큰 수명 기준, 조건부 무효화, 부호 없는 decimal)을 더했다.

- [x] G4AB3: provider 패키지의 module contracts import는 `providers/toss/market_data.go`의 marketdata contracts만 허용된다.
  CHECK: cd services/core && go test -count=1 ./internal/architecture/
  EXPECT: /ok/
  EVIDENCE: 2026-12-04 KST PASS. 같은 import를 `providers/toss/toss.go`에 두면 거절하는 경우를 추가했다.

이 leaf의 통과는 합성 계약 근거일 뿐이다. 실제 토스 응답, 실제 rate limit과 page 크기, 허용 IP 조건, 캔들 시각 라벨의 실제 의미, 캔들의 체결 집계 범위(KRX 단독 또는 KRX+NXT 통합), 형성 중인 봉의 처리, 영문이 섞인 KRX 신규 종목 코드, 미국 종목, 웹소켓은 관찰하거나 지원하지 않았다. 집계 범위는 화면이나 저장에 연결하기 전에 실제 응답으로 확인해야 한다. 미상장 종목은 토스 404가 `TossError{not_found}`로, 빈 첫 page가 `ErrMarketDataNotFound`로 나뉜다. 둘을 어떻게 합칠지는 연결 leaf에서 정한다. 계좌 읽기는 [G4AC](g4ac-toss-account-snapshot-contract.md)다.
