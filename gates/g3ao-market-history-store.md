# Gates: G3AO Market History Store and KRX Daily Collector

Scope: 백테스트용 시장 데이터 이력을 원장 DB 밖의 별도 저장소에 쌓는 첫 단위다. KRX OPEN API의 일별매매정보·종목기본정보·지수 시세를 기준일(`basDd`)마다 한 번 받아, 응답 원문과 출처를 그대로 보관한다. 같은 명령을 다시 실행하면 이미 받은 기준일은 건너뛰고(멱등), 중단된 지점부터 이어 간다. 수정주가는 범위 밖이며 모든 가격은 KRX가 그날 공시한 원가격이다.

기준은 KRX Data Marketplace OPEN API다([서비스 목록](https://openapi.krx.co.kr/contents/OPP/INFO/service/OPPINFO004.cmd), [FAQ](https://openapi.krx.co.kr/contents/OPP/COMM/faq/OPPCOMM004.cmd), [유가증권 일별매매정보](https://openapi.krx.co.kr/contents/OPP/USES/service/OPPUSES002_S2.cmd?BO_ID=JvJFzlAENzZlPBDNGAWC), 2026-12-05 확인). 명세 사본과 공식 예제는 저장소에 두지 않고 테스트 값은 직접 만든 합성 값이다.

## Decision

저장소는 **불변 JSON 관찰 파일 트리**다. 별도 SQLite 파일 대신 이것을 고른 이유는 다음과 같다.

| 기준 | 불변 파일 트리 (선택) | 별도 SQLite 파일 |
| --- | --- | --- |
| 원문 보존 | 응답 바이트를 그대로 넣고 SHA-256을 함께 적음 | 파싱한 열 또는 BLOB |
| 원자성·덮어쓰기 금지 | 기존 `files/private.Publish`(임시 파일 → fsync → hard link). 이미 있는 경로는 실패 | 새 스키마, 열 때 DDL 검증, 문장별 SQL 프로필 규칙이 필요(`candle-checkpoint` 선례) |
| 재개 | 관찰 파일이 있으면 그 기준일은 끝 | 진행 테이블 필요 |
| Python 연구 | 표준 라이브러리 JSON으로 읽음. 파일마다 1 MiB 상한 | 연구 경계 테스트가 `sqlite3`를 금지 |
| 조회 성능 | 기간 전체를 읽으려면 파일 수천 개를 연다 | 색인 조회 가능 |
| 백업 | 기존 `backup`은 `-db` 하나만 다룸. 둘 다 백업 밖 | 같음 |

조회 성능은 수집 단계의 요구가 아니다. 연구가 색인을 필요로 하면 관찰 파일에서 다시 만들 수 있는 파생 색인을 따로 둔다(범위 밖).

## Contract

### 관찰 파일

- 루트는 `-store`로 주는 디렉터리다. 현재 사용자 소유의 mode 0700 디렉터리여야 하고 조상에 공유 쓰기가 없어야 한다. 저장소는 원장 DB를 열거나 바꾸지 않는다. 같은 KRX 키 하나에 저장소 하나를 쓴다(호출 장부가 저장소 단위이기 때문).
- KRX 경로: `<store>/krx/<dataset>/<YYYY>/<basDd>.json`. 이 경로 규칙은 연구 코드와의 계약이며 바꾸지 않는다. 리더는 `^\d{8}\.json$`만 읽는다(중단 뒤 남은 임시 파일 `.omni-*`는 무시).
- 관찰 하나의 형식(제공자 공통):

```json
{
  "schema_version": "market-history-observation.v1",
  "provider": "krx",
  "dataset": "stk_bydd_trd",
  "request": {"host": "data-dbg.krx.co.kr", "path": "/svc/apis/sto/stk_bydd_trd", "query": {"basDd": "20200414"}},
  "fetch_started_at": "2026-12-05T01:00:00.123Z",
  "fetched_at": "2026-12-05T01:00:00.456Z",
  "body_sha256": "<hex>",
  "body": "<응답 본문 문자열 그대로>"
}
```

- `body`는 transport가 압축을 푼 뒤의 응답 바이트를 UTF-8 문자열로 그대로 담는다. 파싱·정규화·숫자 변환을 하지 않는다. `body_sha256`은 그 바이트의 해시이며 우발적 손상 확인용이다(진본 증명이 아니다). 인증키와 요청·응답 헤더는 저장하지 않는다. `fetched_at`이 `fetch_started_at`보다 이르면 저장하지 않는다.
- 파일 전체가 1 MiB(1,048,576바이트)를 넘으면 저장하지 않고 실패한다. 연구 코드의 입력 상한과 같다.
- 다른 제공자는 같은 형식에 자기 경로 규칙을 정한다. 같은 요청의 두 번째 관찰(정정 확인)과 페이지 체인은 이 형식으로 담을 수 있지만 KRX 수집기는 쓰지 않는다.

### 본문 검사

저장 전에 본문을 검사한다. 하나라도 어긋나면 저장하지 않는다.

- 유효한 UTF-8이고 BOM이 없다. 최상위가 키 `OutBlock_1` 하나만 가진 JSON 객체다. 그 값은 객체 배열이다.
- 기준일 필드(`BAS_DD`)가 있는 dataset은 모든 행의 `BAS_DD`가 요청 `basDd`와 같다. 종목기본정보처럼 기준일 필드가 없는 dataset은 이 검사를 할 수 없다(미확인 사항 참고).

### 빈 응답

빈 `OutBlock_1`은 휴장일일 수도, 아직 반영되지 않은 영업일일 수도, 제공자가 잘못 비운 영업일일 수도 있다. KRX는 기준일 데이터를 다음 영업일 08:00 KST에 반영하는데, 연휴가 길면 다음 영업일이 열흘 넘게 뒤일 수 있다. 그래서:

- 행이 있는 응답은 바로 저장한다.
- 기준일이 실행일(KST)보다 14일 이상 앞이고, 같은 실행에서 그 뒤 평일이 행이 있는 응답을 받았을 때만 빈 응답을 휴장일 관찰로 저장한다. 그 전까지는 `pending`으로 세고 저장하지 않으며, 다음 실행이 다시 묻는다. 범위 끝의 빈 날은 그래서 저장되지 않는다.
- 빈 응답이 7평일 연속이면 그 연속 구간을 저장하지 않고 `implausible_empty_run`으로 멈춘다. 2010년 이후 가장 긴 휴장은 2017-10-02~10-09의 6평일이다. 앞으로 7평일 넘는 휴장이 생기면 그 구간은 `-from`을 휴장 뒤로 옮겨 건너뛰고, 그 날들은 저장되지 않은 채로 남는다.
- 요청 대상은 실행일(KST) 전날까지다.

### Dataset

| dataset | 경로 | 기준일 필드 | 하한 |
| --- | --- | --- | --- |
| `stk_bydd_trd` · `ksq_bydd_trd` · `knx_bydd_trd` | `/svc/apis/sto/<id>` | `BAS_DD` | 2010-01-04 (코넥스 2013-07-01) |
| `stk_isu_base_info` · `ksq_isu_base_info` · `knx_isu_base_info` | `/svc/apis/sto/<id>` | 없음 | 같음 |
| `krx_dd_trd` · `kospi_dd_trd` · `kosdaq_dd_trd` | `/svc/apis/idx/<id>` | `BAS_DD` | 2010-01-04 |

이름은 OPEN API의 API ID다. 공개 샘플로 확인한 것은 `stk_bydd_trd`, `stk_isu_base_info`, `kospi_dd_trd`다. 나머지 여섯은 같은 명명 규칙을 따른 추정이며, 틀리면 첫 호출이 실패한다(조용히 넘어가지 않는다).

### 수집 명령

- `krx-daily-collect -store DIR -dataset NAME -from YYYYMMDD -to YYYYMMDD [-max-calls N]`. 인자를 모두 검사한 뒤에 Keychain을 읽는다.
- 대상 기준일은 `from`~`to` 안의 평일이고 오래된 날부터 받는다. 하한 이전과 실행일 이후는 거절한다. 주말은 2010년 이후 정규장이 없으므로 부르지 않는다.
- 관찰 파일이 이미 있는 기준일은 부르지 않는다. 그 경로에 일반 파일이 아닌 것이 있으면 건너뛰지 않고 실패한다. 명령은 기존 파일을 덮어쓰거나 지우지 않는다. 다시 받으려면 사용자가 그 파일을 지운다.
- 비-200, 본문 검사 실패, 크기 초과가 나오면 그 자리에서 멈추고 실패한 `basDd`와 분류를 보고한다. 같은 날짜에서 계속 멈추면 사용자가 원인을 보고 판단한다.
- 저장소 디렉터리 inode에 배타 `flock`을 잡아 같은 저장소의 동시 실행을 막는다(잠금 파일을 만들지 않으므로 크래시 뒤 남지 않는다). 잠금은 저장소 adapter가 소유한다.

### 호출 한도

- KRX 한도는 키당 하루 10,000회다. 저장소에 KST 날짜별 장부 `<store>/krx/calls/<YYYYMMDD>.jsonl`를 두고 요청을 보내기 **전에** 한 줄을 append·fsync한다. 크래시·타임아웃·오류는 모두 많이 센 쪽으로 남는다. 그날 줄 수가 9,500에 이르면 새 요청을 보내지 않고 멈춘다. 장부 줄은 `{"dataset","basDd","at"}`이고 키는 없다. 끝이 잘린 마지막 줄도 한 번의 호출로 센다.
- 장부는 같은 저장소를 쓰는 실행만 센다. `-max-calls`(기본 1,000)는 실행 한 번의 상한이다. 요청 간격은 프로세스 안에서 0.2초 이상이다. 실행 전체에는 시간 제한을 두지 않고 신호(SIGINT·SIGTERM)로 멈춘다. 이미 저장한 파일은 완전하다.

### 자격증명과 전송

- Keychain 항목: 서비스 `com.omni-folio.krx.openapi.v1`, 계정 `credentials`, JSON `{"schema_version":"krx-openapi.v1","auth_key":"..."}`(정확히 두 필드, 8 KiB 이하). `providers/keychain`으로 Go만 읽는다. 키는 1년마다 사용자가 수동 갱신한다.
- `providers/krx`: `https://data-dbg.krx.co.kr` 고정, GET만, redirect 금지, 호출 10초, 본문 1 MiB 상한. 키는 `AUTH_KEY` 헤더로만 보낸다. 200이 아니면 재시도하지 않고 상태 분류만 남긴다. 키·본문·헤더를 오류·로그·파일·stdout에 넣지 않는다.

### 출력

stdout에는 실행 요약 JSON 한 건을 낸다: `schema_version`(`krx-daily-collect.v1`), `dataset`, `from`, `to`, `stored_with_rows`, `stored_empty`(휴장일로 저장), `skipped_existing`, `pending`, `calls`(이번 실행), `ledger_calls_today`(그날 장부 합계), `stop_reason`(`complete` | `run_limit` | `daily_limit` | `failed`). `failed`이면 `failure_kind`가 붙고 종료 코드는 1이다. 기준일을 처리하다 실패하면 `failed_bas_dd`도 붙는다. 분류는 제공자 오류(`unauthorized`, `rate_limited`, `invalid_body`, `response_too_large`, `timeout` 등), `implausible_empty_run`, `observation_too_large`, `store_error`, `ledger_error`, `clock_moved_backwards`(벽시계 기준)다. 행 내용은 출력하지 않는다. 신호로 멈추면 요약 없이 끝나며, 예약만 하고 보내지 않은 장부 줄이 남을 수 있다(많이 센 쪽).

### 생존 편향

FAQ에 따르면 일별매매정보는 그 기준일 장 종료 시점에 상장된 종목 전부를 담고, 이후 상장폐지된 종목도 그 기준일 조회에 나온다. 따라서 기간 안 모든 기준일 파일의 종목코드 합집합이 상장폐지 종목을 포함한 종목군이다. 이 leaf는 원문을 쌓기만 하고 종목군 계산은 연구 쪽 다음 단위로 둔다.

## Architecture

- `providers/krx`: 전송, 자격증명 decode, 본문 검사. module contracts를 import하지 않는다.
- `modules/marketdata/internal/application`: 기준일 목록(평일·하한·전날 경계), 건너뛰기, 빈 응답 정책, 한도 판단, 멈춘 이유. 저장소·장부·호출을 port로 받고 IO와 시계를 직접 쓰지 않는다.
- `modules/marketdata/internal/adapters/history`(새 adapter): 관찰 파일 쓰기·존재 확인, 호출 장부, 디렉터리 잠금. `files/private` 사용.
- `modules/marketdata/internal/adapters/provider`: KRX 클라이언트 생성(Keychain 읽기 포함). `adapters/cli`: 인자, 연결, 출력.
- architecture 규칙: adapters 층의 `providers/krx` import 허용. `providers/krx`의 `ReadSecret`·`DecodeCredentials`·`NewClient`는 provider·CLI adapter와 composition만.

## Checks

- [x] G3AO1: KRX 자격증명 decode, 고정 Keychain 항목, 요청 모양(`AUTH_KEY` 헤더, https 고정 호스트, dataset별 경로), 본문 검사, 상태 분류가 합성 응답에서 계약대로 동작하고 오류에 키가 없다.
  CHECK: cd services/core && go test -count=1 ./internal/providers/krx/
  EXPECT: /ok/
  EVIDENCE: 2026-12-05 KST PASS. 요청 URL·`AUTH_KEY` 헤더 원형 유지·고정 호스트, 자격증명 decode, 본문 형태 거절 18가지와 종목기본정보의 null 행, 비-200 분류, 1 MiB 본문 상한, 오류에 키·본문이 없음을 확인했다. 클라이언트·자격증명의 핵심 검사를 바꾼 mutation 22건을 테스트가 모두 잡았다.

- [x] G3AO2: 관찰 파일 형식(본문 바이트와 SHA-256 일치, 한글 비이스케이프), 덮어쓰기 금지, 1 MiB 상한, 잘못된 UTF-8 거절, 저장소 권한·단일 실행 잠금, 저장소 밖으로 나가는 symlink 거절, KST 날짜별 호출 장부와 잘린 줄 계산.
  CHECK: cd services/core && go test -count=1 ./internal/modules/marketdata/internal/adapters/history/
  EXPECT: /ok/
  EVIDENCE: 2026-12-05 KST PASS. 관찰 파일 왕복, 같은 경로 두 번째 저장 거절, 1 MiB 경계(정확히 상한은 저장, 1바이트 초과는 거절), 잠금 경합, 날짜별 장부와 잘린 줄, 저장소 밖 symlink 거절을 확인했다. 저장소 mutation 13건을 모두 잡았다.

- [x] G3AO3: 수집 명령이 평일을 오래된 날부터 받고 이어받으며, 빈 응답의 14일·뒤 영업일 확인 규칙과 7평일 연속 빈 응답 정지, 하한·실행일 경계, 실행·하루 한도, 첫 실패에서 멈춤, 뒤로 가는 시계 거절, 0.2초 간격을 지키고, 잘못된 인자를 Keychain 읽기 전에 거절한다. architecture 규칙은 KRX 자격증명·클라이언트 생성을 provider·CLI adapter와 composition에만 허용한다.
  CHECK: cd services/core && go test -count=1 ./internal/modules/marketdata/internal/adapters/cli/ ./internal/architecture/
  EXPECT: /ok/
  EVIDENCE: 2026-12-05 KST PASS. 수집·CLI·provider·architecture mutation 39건 중 38건을 잡았다. 남은 1건은 벽시계 비교(`Round(0)`)다. Go 공개 API로는 monotonic 값과 벽시계가 어긋난 시각을 만들 수 없어 테스트로 재현할 수 없고, 독립 리뷰가 overlay 탐침으로 결함을 재현했다. 전체 `make check CORE_TEST_PACKAGES='-timeout=30m ./...'`도 로컬에서 통과했다(Go 50개 패키지, `flutter analyze`, Flutter 508개, research Python 83개, JSON 계약 49개).

- [ ] G3AO4: 실제 키로 확인. 휴장일 하루(2010-02-15)의 응답 모양, 종목기본정보의 먼 두 기준일 `body_sha256` 비교, 추정한 dataset 이름 여섯의 첫 호출.
  CHECK: 사용자가 Keychain 항목을 등록한 뒤 README의 명령으로 하루씩 받는다.
  EXPECT: `-from 20100215 -to 20100216`이 `stored_empty=1`·`stored_with_rows=1`을 내고, 종목기본정보의 두 해시가 다르다.
  EVIDENCE: 2026-12-05 KST 기준 KRX 인증키와 Keychain 항목이 없다. 사용자 등록 뒤로 남긴다.

## Unknowns

- 추정한 dataset 이름 여섯과 그 필드. 지수 시리즈에 TR 지수가 있는지.
- 휴장일 응답이 빈 배열인지 오류인지. 오류면 그 날짜에서 수집이 멈춘다. **대량 수집 전에 실제 키로 휴장일 하루(예: 2010-02-15)를 먼저 부른다.**
- 종목기본정보가 `basDd`를 실제로 반영하는지. 무시하면 과거 파일에 오늘 목록이 들어가 미래 정보가 섞인다. **대량 수집 전에 먼 두 기준일의 `body_sha256`을 비교한다.**
- 응답 charset·BOM. UTF-8이 아니거나 BOM이 있으면 모든 호출이 실패한다(조용히 틀리지 않음).
- 하루 한도가 KST 자정에 초기화되는지, 롤링 24시간인지.
- 데이터 정정 시 KRX가 과거 기준일 응답을 바꾸는지. 바꿔도 이 저장소는 첫 관찰을 유지한다.
- 약관 제6조③·제11조③이 개인 로컬 보관에 어떻게 적용되는지.
- 같은 키를 쓰는 다른 도구의 사용량.
- hard link가 안 되는 파일시스템(exFAT, 일부 동기화 폴더)에서는 저장이 실패한다.
