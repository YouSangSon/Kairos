# Gates: G4AC Toss Account Snapshot Contract

Scope: 자격증명, 실제 토스 호출, 저장·대조·CLI·route 없이 토스증권 계좌 목록, 보유 주식, 대기 주문을 키움과 같은 `BrokerSnapshot` 형태로 정규화하는 경계를 합성 응답으로 증명한다. 토큰·전송·오류 분류는 [G4AB](g4ab-toss-candle-contract.md)를 그대로 쓴다.

기준 명세는 토스증권 Open API `info.version` 1.2.32다. 2026-12-04 KST에 공개 [OpenAPI](https://openapi.tossinvest.com/openapi-docs/latest/openapi.json)도 같은 버전이었다. 명세 사본과 공식 예제는 저장소에 두지 않으며 테스트 값은 직접 만든 합성 값이다.

## Contract

- `NewClient(clientID, clientSecret, aliasKey)`는 32바이트 이상의 alias key를 요구한다. 계좌번호와 주문 ID는 결과에 원문으로 남지 않고 HMAC alias(`toss_account_…`, `toss_order_…`)로만 나간다. 마스킹 계좌는 끝 4자리만 보인다.
- `Snapshot(ctx)`는 `GET /api/v1/accounts`에서 `BROKERAGE` 계좌가 정확히 하나일 때만 진행한다. 알 수 없는 계좌 유형은 건너뛴다. BROKERAGE가 없거나 둘 이상이면 거절하고, 계좌번호(숫자 8~20자리)나 `accountSeq`(양의 정수)가 잘못되면 거절한다. 그 `accountSeq`를 `X-Tossinvest-Account` 헤더로 `GET /api/v1/holdings`와 `GET /api/v1/orders?status=OPEN`을 읽는다.
- 범위는 KR/KRW다. US/USD 보유와, 6자리 숫자 KRX 코드가 아닌 USD 주문은 건너뛴다. 그 밖의 시장·통화 조합(US/KRW, KRX 코드의 USD 주문 등)이나 6자리 숫자가 아닌 KR 종목은 조용히 빼지 않고 거절한다(대조에서 포지션이 사라지는 것을 막는다).
- `exchange=KRX`는 키움과 뜻이 다르다. 키움은 KRX 주문만 걸러 읽지만, 토스는 국내 주문에 SOR(통합) 설정을 요구하므로 보유와 대기 주문에 NXT 체결분이 섞일 수 있다. 토스 응답에는 거래소 필드가 없다.
- 결과는 `source=toss`, `environment=production`, `exchange=KRX`, `currency=KRW`이고 `Complete`는 항상 false다. 이유는 세 가지다. 보유 응답에는 현금·추정예탁자산·대출·신용 금액, 매도가능수량, 비중이 없다. 요약 손익률은 전체 자산을 원화로 환산한 값이라 KRX 범위 값이 아니다. `status=OPEN` 목록은 Open API로 주문할 수 없는 호가 유형(시간외 종가 등)을 빼고 돌려준다.
- 모르는 값은 채우지 않고 빈 문자열로 둔다. 총계의 손익률·추정예탁자산·대출·신용, 포지션의 매도가능수량·비중, 주문의 종목명·거래소, 시장가 주문의 가격이 여기에 해당한다.
- 총계는 요약의 `krw` 값(KRW로 거래하는 국내 보유 합계)에서 매입금액·평가금액·손익을 읽는다. 포지션 손익률은 소수 비율을 정확히 100배 해 percent로 바꾼다. 포지션은 종목순이고 중복이면 거절한다.
- 금액·수량·가격은 G4AB와 같은 부호 없는 decimal이다. 손익 금액과 손익률만 앞의 `-`를 받는다. 반올림된 `-0.0000`은 정확히 0이므로 `0`으로 받고, 부호를 포함해 30자를 넘으면 거절한다. 필수 값이 없거나 null이면 0으로 채우지 않고 읽기를 실패시킨다.
- 대기 주문은 `nextCursor=null`, `hasNext=false`여야 한다(명세상 OPEN은 한 번에 전량). 체결 수량은 0 이상이면서 수량보다 작아야 하고(남은 수량이 없는 OPEN 주문은 거절), 미체결 수량은 그 차이다. 가격이 null인 주문은 시장가로 보고 빈 값으로 두며, `orderType=LIMIT`인데 가격이 없으면 거절한다. 방향은 BUY·SELL만 받는다. 주문 시각은 offset이 있는 시각만 받고 UTC RFC3339Nano로 둔다(키움 주문 시각은 날짜 없는 `HHmmss`라 형식이 다르다). 주문 ID는 URL-safe 문자 256자 이하여야 하고 중복이면 거절한다.
- ledger 저장 검증(`ValidateBrokerSnapshot`)은 `source=kiwoom`만 받으므로 토스 스냅샷은 저장하거나 대조 화면으로 보내지 않는다. 연결하려면 provider별 검증이 먼저 필요하다.

## Checks

- [x] G4AC1: 계좌 선택, 헤더, KR/KRW 범위, 미지원 값 거절, 빈 값 유지, alias·마스킹, 주문 페이지 규칙이 합성 transport에서 계약대로 동작한다.
  CHECK: cd services/core && go test -run '^TestTossSnapshot' -count=1 -v ./internal/providers/toss/
  EXPECT: /PASS/
  EVIDENCE: 2026-12-04 KST PASS(race 포함). 계좌 선택 오류 9가지, 잘못된 보유 28가지(필수 값 누락·null, 필드별 형식·부호 포함), 잘못된 미체결 20가지가 부분 결과 없이 거절됐다. 손실 손익, `-0.0000`의 0 처리, 이름 공백 제거, 계좌마다 다른 주문 alias를 확인했다. 결과 JSON에 계좌번호, 주문 ID, client secret, access token이 없었다. 핵심 검사 57곳을 일부러 바꾼 mutation을 모두 테스트가 잡았다. 여기에는 독립 리뷰가 찾은, 빠진 값을 0·조회 시각·종목코드로 채우는 변경과 필드별 검증을 빼는 변경이 들어 있다.

- [x] G4AC2: provider 패키지의 module contracts import는 `providers/toss/market_data.go`의 marketdata contracts와 `providers/toss/account.go`의 ledger contracts만 허용된다.
  CHECK: cd services/core && go test -count=1 ./internal/architecture/
  EXPECT: /ok/
  EVIDENCE: 2026-12-04 KST PASS. 같은 ledger import를 `providers/toss/market_data.go`에 두면 거절하는 경우를 추가했다.

이 leaf의 통과는 합성 계약 근거일 뿐이다. 실제 토스 응답(decimal 표기, `-0.0000` 여부, 주문 ID 문자 집합, 시각 정밀도), 계좌 여러 개 중 선택, 허용 IP 조건, 실제 rate limit, 현금과 대출, 미국 보유·주문, 저장과 원장 대조, 화면 연결은 관찰하거나 지원하지 않았다. 주문 시각은 UTC RFC3339Nano라 소수 자릿수가 달라 문자열 순서와 시각 순서가 다를 수 있다. 키움 검증기처럼 문자열로 순서를 검사하는 코드에 넣기 전에 정해야 한다.
