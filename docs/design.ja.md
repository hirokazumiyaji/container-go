# container-go 設計ドキュメント

English (primary): [design.md](design.md)

作成日: 2026-08-18（v0.2 バックエンド節を 2026-08-19 追記）
最終同期: 2026-10-26
対象: Apple Container CLI 1.2.2 と 1.3.0（macOS 26 以降、Apple Silicon。リポジトリの根拠で表した version）、Docker 29.x（ローカル 29.7.2 と v29 inspect fixture。Linux、Windows、macOS）、root module Go 1.26 以降、nested `bench/` module Go 1.26 以降

この文書は現在のチェックアウトにある実装を説明する。
「実装フェーズ」の節は初期設計の歴史として残るが、現在の API や今後のロードマップを約束するものではない。
現在の節で説明する公開 API と動作は、実装とテストを基準にしている。
backend に存在しない capability（たとえば Apple Container の `--since`
log option の不在）は、未実装の作業ではなく現在の動作として説明する。
リリースの履歴は CHANGELOG.md に置く。

最新のタグ付きリリースは `v0.3.0`（2026-10-26）です。
このチェックアウトはそのタグより後の開発版です。
`v0.3.0` モジュールには Go 1.26 以降が必要で、nested `bench/` モジュールにも
Go 1.26 以降が必要です。`CHANGELOG` の `0.3.0` 節に記載した API、
すなわち `LogsOptions` / `LogsWithOptions`、追加された
`wait.ForHTTP` の setter、公開型 `wait.AllStrategy` / `AnyStrategy` と
合成 strategy の `WithStartupTimeout`、root の `CLIError`、
`ErrContainerNotFound`、`ErrGenerationReplaced` はリリースに含まれます。
基本の `Run`、options、lifecycle、endpoint、`Exec`、
`Logs`、`FollowLogs`、copy、pull policy、Reuse、Cleanup、backend 選択、
元の wait strategy は `v0.2.0` に存在しています。

## 目的

**container-go** は、Apple Container（[apple/container](https://github.com/apple/container)）と Docker をバックエンドとする testcontainers スタイルの Go ライブラリである。
Go のテストコードから使い捨てコンテナを起動し、接続情報を返し、作成したコンテナを通常のテスト終了時と異常終了時のベストエフォート経路で削除する。

先行事例として、Rust には [shiguredo/container-rs](https://github.com/shiguredo/container-rs) がある。
本ライブラリは同じ問題領域を Go で扱うが、実現方式は後述のとおり異なる。

設計上の制約は次の三つである。

- **最小依存**：標準ライブラリと、プラットフォームの process と file 操作に使う `golang.org/x/sys` のみを依存する。コンテナクライアントのサードパーティ Go モジュールは使わない。
- **セキュリティ**：subprocess argv でインジェクションを防ぐ。現在の watchdog reaper は inspect output をメモリ上で解析し、raw JSON を disk に staging しない。旧バージョンの staging file には環境データが残り得るため、そのバージョンを実行した環境では後述の Security 節の cleanup 手順に従う。
- **パフォーマンス**：テストスイートを左右するのはコンテナ（VM）の起動時間である。ライブラリ側のオーバーヘッドをそれに対して無視できる水準に保ち、並列起動を妨げない。

## 前提とする Apple Container の仕様

設計の根拠となる Apple Container の CLI・ソース仕様(フィクスチャは 1.2.2 と
1.3.0)を先に整理する。API サーババージョンは live check が必要になった時点で
実行時に取得し、CLI バージョンから推測しない。取得できない場合は確認済みとは
扱わず、利用不可として報告する。これは 1.2.x や 1.3.x のすべての release を
確認済みとする互換性宣言ではない。

- ホスト要件は macOS 26 以降かつ Apple Silicon である。
- 既定では、各コンテナは軽量 VM として起動し、vmnet ブリッジ（network は `default`、`192.168.64.0/24`）上の実 IP を持つ。ホストはこの IP に直接到達できるため、ポート公開（`--publish`）は必須ではない。
- すべての操作は `container` CLI から行える。`ls --format json` と `inspect` は機械可読な JSON を返し、追加フィールドは `internal/inspect` が無視する。
- CLI は launchd 配下の `container-apiserver` と XPC で通信する。サービスが未起動だとコマンドは失敗し、`container system status` で状態を確認する。
- コンテナ名がそのまま ID になる。共有 library guard は
  `^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$` で、1 文字から 63 文字までを受け付ける。Apple Container の CLI はより厳密な 2～63 文字の規則 `^[a-zA-Z0-9][a-zA-Z0-9_.-]{1,62}$` を持ち、Apple バックエンドは image 解決の前にこれを適用する。
- ヘルスチェック、`wait` コマンド、イベントストリーム、`ls` のラベルフィルタ、実行中コンテナへの再アタッチは存在しない。必要な動作はクライアント側で実装する。
- `--label` は存在するが、ラベルの絞り込みは JSON 出力をクライアント側で行う必要がある。ラベルキーは小文字の Docker/OCI 形式に限られる。
- `run`/`create` は Linux image のみを実行する。platform grammar は `os/arch[/variant]` で、bare `linux` や architecture に定義されていない variant を拒否する。Apple では platform 未指定時の `CONTAINER_DEFAULT_PLATFORM` を実効 cfg platform に解決し、image inspect、pull flight、pull、run で同じ値を使う。resource / forwarding の制約として memory は 200 MiB 以上、publish port は 2〜65535、publish descriptor は最大 64 個。network name は英小文字の 1〜63 文字で、英数字の途中にだけ dot/hyphen/underscore を使える。
- `container cp` は実行中のコンテナに対してのみ使える。copy-out には型を保持し symlink を追跡しないモードがなく、確認したバージョンでは host 側の検証前に symlink、FIFO、device node を dereference/consume することがある。そのため `CopyFileFromContainer` は Apple Container では `ErrCopyFileFromContainerUnsupported` を返し fail closed する。Docker では client/server の両方が 29.7.0 以上を必要とし、copy-out の tar archive を stdout へ stream して regular file 以外の entry と上限超過の header を本体の書き込み前に拒否し、private な上限付きファイルへ書いたあとで、必要な flag を host が扱える場合に host 側の Lstat/open 検査を維持する。どちらの条件も満たさない場合は fail closed する。
- エラー分類は `engine_apple_errors.go` と `engine_docker_errors.go` の、backend binary・command・行頭固定の CLI stderr 形式に依存する(名前衝突、image/container missing)。1.2/1.3 と Docker 29 の記録フィクスチャ、および `cli_compat_integration_test.go` のライブ CLI で回帰を確認する。capability matrix はさらに `CONTAINERGO_BACKEND=apple` と `CONTAINERGO_APPLE_LIVE=1` を要求し、API サーババージョンを確認できない場合は skip する。
- Apple の `run`/`create` には image 解決を止める `--pull=never` 相当がないため、厳密な `PullNever` は保証できない。backend は CLI 呼び出し前に `ErrPullNeverUnsupported` で拒否し、`PullMissing`/`PullAlways` を明示的な fallback とする。厳密な no-fetch は Docker だけが保証する。

## 実現方式の選定

実現方式の候補は二つである。

- **CLI ラッパー方式**：`os/exec` で `container` CLI を子プロセスとして起動し、JSON 出力を解釈する。
- **XPC 直結方式**：container-rs が採る方式で、`container-apiserver` の XPC サービスを C ブリッジ経由で直接呼ぶ。

本ライブラリは CLI ラッパー方式を採用する。
理由は次の三点である。

第一に、最小依存要件との整合である。
XPC 直結方式は cgo と自前の C ブリッジを必要とし、ビルドに macOS SDK が絡む。
CLI ラッパー方式は、プラットフォームの process 操作に使う `golang.org/x/sys` を除いて純 Go・標準ライブラリで完結し、`CGO_ENABLED=0` でもビルドできる。

第二に、安定性である。
XPC のルート名やメッセージ構造は Apple Container の内部実装であり、互換性の保証がない。
CLI はユーザー向けの公開インターフェースであり、JSON スキーマも Swift の公開ソースで確認できる。

第三に、性能上の差が問題にならないことである。
子プロセス起動のコストは 1 呼び出しあたり数十ミリ秒程度で、コンテナ（VM）起動の数秒に対して十分小さい。
テスト用途では XPC 直結による短縮効果を体感しにくい。

CLI ラッパー方式の弱点は、CLI のバージョン間で出力形式が変わることと、CLI が公開していない機能（ラベルフィルタなど）を使えないことである。
実装は inspect と Apple の list データに JSON を使い、バックエンドが提供する場合は Docker の機械向け name 出力と run ID も解析する。
人が読む表は解析しない。
CLI が公開しない機能はクライアント側フィルタで代替する。

## 公開 API

API の形は testcontainers-go（v0.44 系）の新 API に寄せる。
既存の testcontainers ユーザーが学習なしで使えることを狙う。

モジュールパスは `github.com/hirokazumiyaji/container-go`、ルートパッケージ名は `container` とする。

### 基本的な使い方

```go
package docexample

import (
    "context"
    "testing"

    container "github.com/hirokazumiyaji/container-go"
    "github.com/hirokazumiyaji/container-go/wait"
)

func TestRedis(t *testing.T) {
    ctx := context.Background()

    ctr, err := container.Run(ctx, "redis:7-alpine",
        container.WithExposedPorts("6379/tcp"),
        container.WithEnv(map[string]string{"REDIS_ARGS": "--appendonly yes"}),
        container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
    )
    container.Cleanup(t, ctr) // nil 安全。t.Cleanup で Terminate を登録する
    if err != nil {
        t.Fatal(err)
    }

    endpoint, err := ctr.Endpoint(ctx, "6379/tcp") // 例: "192.168.64.3:6379"
    if err != nil {
        t.Fatal(err)
    }
    _ = endpoint
}
```

### Run とオプション

以下はシグネチャの一覧であり、実行する source file ではありません。

```text
func Run(ctx context.Context, image string, opts ...Option) (*Container, error)
```

コンテナを新規作成する必要がある場合、`Run` は選択した pull policy に従ってイメージを解決・適用してから待機戦略を完了する。
既定の `PullMissing` はローカルイメージストアを検査し、イメージがないときだけ明示的に pull する。
`PullAlways` は新規コンテナ作成の試行ごとに明示的な pull を要求する。`PullNever` は Docker では strict で、`--pull=never` を渡し、image がなければ `ErrImageNotFound` を返す。Apple Container には同等の run-time switch がないため、`Run` は `ErrPullNeverUnsupported` でこの policy を拒否する。起動後の操作や待機が再利用でない経路で失敗した場合は、作成したコンテナをロールバックしてからエラーを返す。Reuse の共有ライフタイムは後述の別契約で扱う。

オプションは functional options で提供する。
以下は現在の開発チェックアウトの API 一覧である。
ここで列挙した基本 option は `v0.2.0` にもあった。
`LogsOptions` / `LogsWithOptions`、追加 HTTP setter、公開型
`AllStrategy` / `AnyStrategy` の合成 `WithStartupTimeout` は
`CHANGELOG.md` の `0.3.0` 節に記載されている。本文が現在の開発版追加と
記すものはその節より後の追加である。

- `WithExposedPorts(ports ...string)`：接続対象のコンテナポート（`"6379/tcp"` 形式）を宣言する。`MappedPort` と `Endpoint` はこの宣言を解決に使える。Docker は宣言したポートを自動公開し、Apple Container は既定でコンテナ IP から解決する。Apple ではこれは handle 側の endpoint 宣言であり、backend に別の `--expose` flag を渡さない。
- `WithEnv(env map[string]string)`：環境変数を設定する。値はコマンドライン引数ではなく一時ファイル経由で渡す。
- `WithCmd(cmd ...string)` / `WithEntrypoint(entrypoint string)`：コマンドとエントリポイントの上書き。エントリポイントは `docker run --entrypoint` の仕様どおり 1 トークンとする。複数トークンは `WithCmd` を使う。
- `WithWaitStrategy(s wait.Strategy)`：起動完了の判定方法を指定する。
- `WithName(name string)`：コンテナ名を指定する（省略時は `containergo-<ランダムな 16 進数>`）。共有の 1～63 文字 guard を使う。Apple のより厳密な 2～63 文字 rule は Apple バックエンドの preflight が image 解決前に強制する。
- `WithLabels(labels map[string]string)`：追加ラベルを指定する。ライブラリが管理するラベルは予約済みである。
- `WithMounts(mounts ...Mount)`：bind、名前付きボリューム、tmpfs のマウントを指定する。bind source は host OS の path 構文を使うため、ローカル Docker daemon では Windows の host path も受け付ける。remote Docker daemon への bind mount は、daemon が source path を自分の host で解決するため `ErrUnsupportedCapability` で拒否する。
- `WithFiles(files ...File)`：起動後のコンテナへ通常ファイルとディレクトリをコピーする。各 `File` は `HostPath` と `Content` のどちらか一方だけを設定し、`Mode` で非公開ステージング上の Unix permission bits を上書きできる。option 評価時にはルートがシンボリックリンクまたは特殊ファイルなら拒否し、ディレクトリはコピー実行時にツリーとしてスナップショットされ、内部のシンボリックリンクや特殊ファイルはエラーになる。コピーに失敗すると `Run` をロールバックする。directory root は source の basename を付けず、中身を `ContainerPath` へコピーするため、reuse の attach を繰り返しても nest しない。この `<staged>/.` source form は Docker が定義しており、Apple も同じ form を受け取るが、検証は Apple integration suite が backend 利用可能な host で行う（利用できない場合は skip）。directory root の `Mode` は 0 でなければならない。`ContainerPath` は重複やディレクトリ prefix の重なり（例: `/config` と `/config/config.json`）を option 評価時に拒否する。コピーは並行実行されるため、重なりを拒否することで同じ入力に対する結果を決定的にし、独立した destination の並行コピーは維持する。`WithReuse` では attach caller を含むすべての caller でコピーされ、attach 時の失敗は共有コンテナを削除せずエラーを返す。
- `WithPostReadyHook(fn)`：readiness 後、`Run` の返却前に初期化処理を実行する。失敗時は通常 Create を rollback し、作成者の `WithReuse` は generation を破棄する。attach caller もフックを実行するが、作成者との同期はないため、caller 間の初期化は冪等にするか readiness で完了を検出する。
- `WithTestLogger(t)`：テストの間、コンテナ log を `t.Logf` へ転送する。新規コンテナは履歴を replay し、Docker の reuse attach は時計ずれで直後の log を落とさないよう attach の少し前から resume する。行は structural な秘密 pattern と token 境界で一致した設定値を redact し（短すぎる値は対象外）、複数行の PEM 秘密鍵 block を抑止し、CR/CRLF を改行へ正規化して terminal 制御文字を escape する。`WithTestLogOnFailure(t)` は bounded な代替で、直近 64 KiB を ring buffer に保持し、`t.Cleanup` 時に test が失敗したときだけ redact 済み log を出力する。
- `WithPublishedPort(spec string)`：ホスト側ポートの明示的な公開を指定する。host-ip を省略すると全インターフェースに bind される（Docker の既定は `0.0.0.0` と `::`）ため、ローカルテストでは `127.0.0.1:` を付ける。Apple Container は通常コンテナへ直接接続し、Docker は `WithExposedPorts` で宣言したポートを daemon が host port へ自動公開する。特定の host port が必要な場合だけ明示的な binding を使う。
- `WithPullPolicy(policy PullPolicy)`：`PullMissing`（既定）、`PullAlways`、`PullNever`（Docker のみ。Apple は `ErrPullNeverUnsupported`）を選ぶ。`WithReuse` の attach 前にも `PullAlways` は image を fetch する。
- `WithReuse()`：名前付き `Run` を get-or-create にする。attach caller にも `WithFiles` と `PullAlways` が適用される。CPU、shm、capability、ulimit、extra host、hostname の option は reuse の互換性 identity に含まれ、既存コンテナと一致しなければならない。capability は requested-subset rule で、要求した `--cap-add`/`--cap-drop` のすべてが存在する必要があり、空の要求は inspect された任意の capability set を受け入れる。memory、user、working directory、entrypoint、cmd、mounts、custom labels、read-only root filesystem、init、DNS server のリスト、stop signal は作成 fingerprint と完全一致する必要があり、省略した option も含めて比較する。`WithReuseEnvFingerprint` を指定しない限り、`env` の差は attach 時に無視する。
- `WithReuseGroup(group string)`：再利用するコンテナにラベルを付け、`PruneReuseGroup` の対象にする。`WithReuse` が必要で、attach 時は group の完全一致を要求し、共有 flight のキーにも含める。`PruneReuseGroup` は `WithReuseGroup` と同じ group grammar を使う。
- `WithReuseEnvFingerprint()`：`WithReuse` の環境変数一致を opt-in する。library は環境変数の key と value の組を sort したものの SHA-256 digest を予約ラベルに保存し、生の値をラベルにも argv にも書かない。この option を指定した attach caller は同じ digest を必要とし、見つからないか異なる場合は `ErrReuseMismatch` を返す。ラベルのない既存コンテナは再作成が必要。option を指定しない場合は環境変数差分を従来どおり無視する。この option は `WithReuse` が必要。
- `WithCPUs(v float64)` / `WithMemory(size string)`：リソース制限を指定する。`WithCPUs` は `0.5` のような小数を受け付け、zero 以下と非有限値を拒否する。Apple Container は整数のみを受け付けるため、小数は `ErrUnsupportedCapability` で拒否する。`WithMemory` と `WithShmSize` は整数と任意の `K`/`M`/`G`/`T`/`P` suffix の同じ文法を使い、zero と overflow を拒否する。
- `WithShmSize(size string)`：`/dev/shm` のサイズ（例: `64M`）を指定する。Docker と Apple Container はどちらも `--shm-size` として渡す。
- `WithPrivileged()`：Docker の `--privileged`。Apple Container に相当する capability はなく、`ErrUnsupportedCapability` で拒否する。
- `WithCapAdd(caps ...string)` / `WithCapDrop(caps ...string)`：Linux capability を追加・削除する。名前は optional な `CAP_` prefix 付きの大文字（または `ALL`）で、重複は prefix に関係なく無視し、caller の表記をそのまま渡す。両 backend が `--cap-add` / `--cap-drop` をどちらの形式でも受け付ける。
- `WithUlimit(name string, soft, hard int64)`：Docker の `name=soft:hard` 形式で resource limit を指定する。名前は Docker の小文字集合（`nofile`、`memlock`、`nproc` など）。`-1` は無制限を表す。`-1` 未満、有限の hard を超える soft、同名の重複を拒否する。
- `WithExtraHost(host, ip string)`：Docker の `--add-host host:ip`。IP には `host-gateway` を指定できる。同名または衝突する entry は拒否する。Apple Container に extra host の capability はなく、`ErrUnsupportedCapability` で拒否する。
- `WithHostname(name string)`：Docker の `--hostname`。RFC 1123 の hostname grammar と 63 byte の UTS nodename 上限で検証する。Apple Container に `--hostname` flag はなく、`ErrUnsupportedCapability` で拒否する。
- `WithReadOnlyRootFS()`：コンテナのルート filesystem を読み取り専用にする（Docker と Apple Container の `--read-only`）。書き込みが必要な path は `WithMounts` で渡す。
- `WithInit()`：signal を転送して孤児 process を回収する軽量 init を有効にする（Docker と Apple Container の `--init`）。
- `WithDNS(servers ...string)`：カスタム DNS nameserver を繰り返し指定可能な `--dns` flag として追加する。各値は IPv4 または IPv6 の IP address リテラルでなければならず、空文字、不正な値、flag 形式の値は backend 呼び出し前に拒否する。Docker と Apple Container はどちらも繰り返し指定を受け付ける。
- `WithStopSignal(signal string)`：Docker の `--stop-signal`。1〜64 の Linux signal 番号、`SIGTERM` や `TERM` のような標準の大文字 signal 名、または `SIGRTMIN+3` や `SIGRTMAX-1` のような realtime 表記として検証し、小文字、未知の名前、範囲外の番号、flag 形式の値は拒否する。Apple Container に実行時の stop-signal flag はなく、`ErrUnsupportedCapability` で拒否する。
- `WithUser(u string)` / `WithWorkDir(dir string)`：実行ユーザーと作業ディレクトリを指定する。
- `WithNetwork(name string)`：既存の名前付きネットワークへ接続する。省略時は Docker が daemon の既定 network（Linux では `bridge`、native Windows では `nat`）を使う。
- `WithNetworkAliases(aliases ...string)`：Docker の `--network-alias` として network-scoped DNS alias を追加する。明示的な user-defined `WithNetwork` が必要で、default bridge（`bridge`/`nat`）、`host`、`none` は `*ConfigError`、Apple は `ErrUnsupportedCapability` で拒否する。alias は DNS label として検証し、reuse の互換性比較にも含める。
- `Client.NewNetwork(ctx, name, opts...)` / `Network.Remove(ctx)`：Docker 専用の user-defined network 作成・削除。network には library の managed・session・creation label と `WithNetworkLabels` の値が付く。`Network` は `Name`、`ID`、`Labels`、`Remove` を公開し、削除は Docker の immutable network ID を対象にする。既に存在しない network の削除は冪等に成功し、endpoint が接続中なら `ErrNetworkInUse` を返す。作成失敗後の cleanup 失敗は `*NetworkCleanupError`（`ErrCleanupFailed` に一致）で返す。名前は共有 network grammar を使い組み込み名を拒否する。Apple Container は CLI 呼び出し前に `ErrUnsupportedCapability` を返す。Prune と reaper の統合はクリーンアップ節を参照。
- `WithPlatform(p string)`：`linux/amd64` のようなイメージプラットフォームを指定する（Apple Container では Rosetta を含む）。


バックエンド中立の CLI 面にないオプションは意図的に提供しない。
公開 API に汎用ログ注入用のフックはない。テスト専用の `WithTestLogger` と `WithTestLogOnFailure` はある。
ログを使うには `FollowLogs` / `FollowLogsWithOptions` でストリームを取得するか、`Logs` と `LogsWithOptions` でスナップショットを取得する。

### Container ハンドル

以下のシグネシャ一覧には現在の開発版メソッドも含まれます。実行する
source file ではありません。

```text
type Container struct {
    // unexported fields omitted
}

func (c *Container) ID() string
func (c *Container) Host(ctx context.Context) (string, error)
func (c *Container) MappedPort(ctx context.Context, port string) (int, error)
func (c *Container) Endpoint(ctx context.Context, port string) (string, error)
func (c *Container) ContainerIP(ctx context.Context) (string, error)
func (c *Container) State(ctx context.Context) (State, error)
func (c *Container) Exec(ctx context.Context, cmd []string, opts ...ExecOption) (int, io.Reader, error)
func (c *Container) ExecTo(ctx context.Context, cmd []string, output io.Writer, opts ...ExecOption) (int, OutputStats, error)
func (c *Container) Logs(ctx context.Context) (io.ReadCloser, error)
func (c *Container) LogsWithOptions(ctx context.Context, opts LogsOptions) (io.ReadCloser, error)
func (c *Container) LogsTo(ctx context.Context, output io.Writer, opts LogsOptions) (OutputStats, error)
func (c *Container) FollowLogs(ctx context.Context) (io.ReadCloser, error)
func (c *Container) FollowLogsWithOptions(ctx context.Context, opts FollowLogsOptions) (io.ReadCloser, error)
func (c *Container) FollowLogsToWithOptions(ctx context.Context, output io.Writer, opts FollowLogsOptions) error
func (c *Container) CopyToContainer(ctx context.Context, hostPath, containerPath string) error
func (c *Container) CopyContentToContainer(ctx context.Context, content []byte, containerPath string, mode fs.FileMode) error
func (c *Container) CopyFileFromContainer(ctx context.Context, containerPath string) (io.ReadCloser, error)
func (c *Container) Shared() *Container
func (c *Container) Created() bool
func (c *Container) Reused() bool
func (c *Container) Stop(ctx context.Context, timeout *time.Duration) error
func (c *Container) Terminate(ctx context.Context) error
```

`Stop` は duration を受け付ける。非 nil の timeout は非負でなければならず、negative の場合は CLI 呼び出し前に拒否される。両 backend は whole seconds を受け付けるため、正の sub-second timeout は切り上げ、0 は即時終了を要求し、丸めた秒数が backend limit（確認した両 CLI では `math.MaxInt32` 秒）を超える値は拒否される。timeout は操作の query budget にも加算される。

`Exec` は有限時間かつバッファリングされる操作で、終了コードと stdout+stderr を返す（非ゼロ終了は結果であり error ではない）。`WithExecStderr(w)` は stderr を分離し、`Exec` は stdout のみ、`ExecTo` は stderr を `w` へ流す。この場合 `WithExecMaxBytes` は stdout のみを制限し、両 stream に同じ比較可能な writer 値（通常は同じポインタ）を渡した場合は書き込みを直列化する。異なる wrapper や比較不能な動的型は同じ writer として検出されない。`WithExecStdin(io.Reader)` は reader を command の stdin へ接続し、`exec -i` を付与する。nil または typed-nil の reader は `*ValidationError` になる。runner は `StdinRunner` を直接実装するか `ExecRunner` を embed して継承する必要があり、満たさない場合 Exec/ExecTo は backend を起動する前に `ErrUnsupportedCapability` を返す。command の終了時と context 取消時は child の stdin pipe と `io.Closer` を実装する reader を閉じ、その copy を bounded な猶予だけ待つ。Go は closable でない reader の Read を中断できないため、その copy は read が戻るまで local lifecycle より長く残ることがあるが、child は terminate され reap される。非 EOF の read error は command が成功していても結果と一緒に返す。caller は EOF に達するか `Close` が pending Read を解除する入力を渡す必要がある。caller の context に deadline がない場合は 30 秒の既定 deadline を適用する。正の `WithExecTimeout(d)` を指定した場合、effective deadline は `d` と caller の deadline の早い方です。`WithExecTimeout(0)` は library の既定 deadline のみを無効化し、caller の deadline は取り除かない。長寿命のプロセスは通常 `WithCmd` で本体コマンドとして起動し、出力は `FollowLogs` で取得する（Long-open な Exec は避ける）。
backend、timeout、cancellation error の場合も、failure 前に生成された partial stdout+stderr を reader に保持し、分類済み error とともに返す。CLI が返した終了コードが利用できる場合は、最初の戻り値にも保持する。command の起動中実際に context error が競合した場合だけ、その分類は終了コードに依存しません。Windows の `Process.Kill` が終了コード `1` を返す場合でも、その status を保持したまま型付き error を返します。後から inspect が deadline を使い切っただけでは `ExecTerminationError` にはなりません。
context 取消時は stable process identity を持つ Unix target でのみ、直接の command lifecycle が所有する間だけ local CLI process group を停止します。Linux では `waitid(WSTOPPED|WNOWAIT)` で停止状態を確認できない場合、pidfd へ直接 signal を送り、古い PGID には signal を送りません。group signal の後は直接の子にも kill を送ります。この identity を持たない Unix target は直接の子 handle だけを使います。直接の子を回収した後は古い process group ID に signal を送りません。
Windows では lifecycle が `OpenProcess` handle を保持し、`TerminateProcess` で直接の子だけを終了します。detach された descendant や親を付け替えられた descendant は保証外です。終了済み child への kill 成功は active process の証拠として扱いません。
Windows 固有の lifecycle test は build constraint 付きで、exit-259 の active-child test も含め `windows-latest` の unit job で実行します。
backend CLI には exec instance を kill する共通操作がないため、active-child の証拠が利用できる場合に `*ExecTerminationError`（`errors.Is(err, ErrExecTerminationUnsupported)`）を返します。保守的な direct-handle fallback では remote process の終了を主張せず context error だけを返すことがあります。process が残り得るため、caller は container を terminate するか backend 固有 cleanup を実行します。したがって error が non-nil でも reader を読む必要があります。Linux の stable identity は pidfd が process を参照する。pidfd 非対応 kernel では、他の Unix target と同じく保守的な direct-handle fallback を使う。

`WithExecEnv`、`WithExecUser`、`WithExecWorkDir` は個別の exec 呼び出しを設定する。環境変数の値は `WithEnv` と同じ一時ファイル方式を使う。
`Logs` と、成功する `LogsWithOptions` 呼び出しは backend command が終了するため有限のスナップショットを返す。`LogsWithOptions` は `LogsOptions.MaxBytes` が正のときだけ結合出力の先頭 byte を上限まで保持する。`Logs` は全出力を要求する。`LogsOptions` は backend 固有で、Docker は `Tail`、`Since`、`Timestamps` を受け付ける。確認した Apple Container CLI の各 version は tail に `-n` を使い、`--since` と `--timestamps` option を持たないため、Apple backend は `Tail` を `-n` に対応させ、`Since` と `Timestamps` を `ErrUnsupportedCapability` で拒否する。範囲を指定しても大きさはコンテナ出力に依存する。`FollowLogs` は意図的に上限のない stream で、リーダーを閉じるか context をキャンセルするまで続く。`FollowLogsWithOptions` と `FollowLogsToWithOptions` は `FollowLogsOptions{Tail, Since, Timestamps}` を stream に適用し、`Tail` が 0 の場合は利用可能な履歴をすべて replay する。`LogsOptions` と `LogsWithOptions` は `CHANGELOG.md` の `0.3.0` 節に記載されており、`FollowLogsOptions` 系 API はそれより新しい。`Terminate` は世代ガードを持ち、Apple の名前ベース削除は有効な creation generation を、Docker の削除は immutable UID を要求する。reuse と failed-create の経路も同じ ownership 情報を削除前に要求する。


`LogsOptions.Tail`、`FollowLogsOptions.Tail`、`MaxBytes` は非負として検証され、`WithMemory` と `WithShmSize` は zero と overflow を拒否し、`WithMounts` は unknown な `MountType` を拒否する。`PruneReuseGroup` は `WithReuseGroup` と同じ group grammar を使う。

`Terminate` は Apple Container では `container delete --force`、Docker では `docker rm --force` に対応する。要求した target を含まない inspect 結果も含め、backend が認識した not-found CLI failure を成功として扱うため、冪等性の主張は not-found と delete 成功を対象にする。malformed な inspect response は沈黙した success ではなく error になり、unrelated な delete failure はそのまま返る。`Cleanup(t, ctr)` と `TerminateContainer(ctx, ctr)` は nil 安全なヘルパーであり、`Run` のエラーを確認する前にクリーンアップを登録できる。`TerminateContainer` は caller の context を使い、`Cleanup` と `StrictCleanup` は `terminateTimeout`（既定 30 秒）の context を渡して teardown の予算を維持する。

`CopyFileFromContainer` は安全な host file-open semantics を持つ Docker バックエンド向けの copy-out API である。Docker は `docker cp <id>:<path> -` の tar archive を stdout へ stream する。archive は regular file の entry を 1 つだけ含む必要があり、header は本体の byte が host に届く前に検査する。header の size が `MaxCopyFileFromContainerSize` を超えた時点で CLI を終了する。本体は上限付きの writer を通して private な 0600 ファイルへコピーするため、上限超過や regular file でない entry が host の staging tree に書き込まれることはない。抽出後の private ファイルは Lstat で検査し、link を追跡しない open で開き、open した descriptor が検査したファイルと同じであることを確認する。Apple Container の CLI は host が結果を開く前にすべての source file type を保持・拒否できず、この streaming copy-out も実装していないため、`container cp` を起動せず `ErrCopyFileFromContainerUnsupported` を返す。設定した runner は streaming `RunTo` extension を実装している必要があり (`ExecRunner` は実装済み)、`Run` だけを実装した custom runner は copy-out stream をメモリに buffer せず同じ error で fail closed する。Docker の copy-out は client と server の両方が 29.7.0 以上である必要がある。メソッドは private な一時ディレクトリを作成する前、および `docker cp` を実行する前に両方のバージョンを確認し、確認できない場合は同じ error で fail closed する。no-follow/nonblocking な file open がない host も同じ error で fail closed する。Windows では Go 1.23 から 1.25 が `os.OpenFile` に必要な Windows file flag を伝播しないため、Docker の copy-out には Go 1.26 以降が必要である。返却する reader は copy 後に staging file が成長しても `MaxCopyFileFromContainerSize` で上限を維持する。`CopyToContainer` は両バックエンドで使用できる。

`CopyToContainer` は通常ファイルとディレクトリを受け付ける。
各 source entry は、最終要素のリンクを追わずに一度だけ開く。
ディレクトリ内の child は、既に開いた親ハンドルからの相対 open で取得する。
そのハンドルを、backend CLI の実行前に現在のユーザー専用の staging root へコピーする。
`WithFiles` も同じ経路を使い、通常ファイルとディレクトリを受け付ける。
option 評価時にはルートがシンボリックリンクまたは特殊ファイルなら
`ValidationError` で拒否し、ディレクトリ内部のシンボリックリンクや特殊ファイルは
スナップショット作成時にエラーにする。directory root は `<staged>/.` の source form
を使い、source の basename ではなく中身を `ContainerPath` へコピーする。
Docker はこの form を定義しており、Apple も同じ form を受け取るが、検証は
Apple integration suite が backend 利用可能な host で行う（利用できない場合は skip）。
`CopyToContainer` は従来どおり backend `cp` の意味論（既存 directory では
basename の下へ nest し得る）を維持する。
staging と CLI には独立した deadline を設定し、caller の deadline は両方に優先する。
ディレクトリは file bytes、entry 数、深さ、訪問したパス metadata の合計で制限する。
スナップショットが保持するのは名前、バイト列、Unix permission bits だけで、timestamp、owner、setuid/setgid、ACL、extended attributes、alternate data stream、sparse layout、hardlink identity は保持しない。

`File.Content` と `CopyContentToContainer` は、メモリ上のバイト列を 1 つの regular file として同じ現在ユーザー専用 staging root へ書き込む。
ステージングファイルは `0600` で作成し、`File.Mode`（または `mode` 引数）が非 0 ならその値へ変更する。
0 は host file の permission を保持し、Content では `0600` を既定値にする。
permission bits 以外の bit は拒否するため、0 で mode `0000` を要求することはできない。
Content は `MaxCopyToContainerSize` の上限を共有し、container path から導出しない固定のステージング名を使う。
Content は argv、error、診断に含めない。
staging は成功、失敗、キャンセルのいずれでも削除し、backend copy 中の失敗も同様である。

### 出力の契約

CLI の出力には、全量を保持する互換モードと、caller の sink へ直接流す bounded/streaming モードがある。`Exec` で `WithExecMaxBytes` を指定しない場合、`Logs`、`LogsOptions.MaxBytes` が 0 の場合は、既存呼び出しとの互換性のため全量を保持する。この経路は信頼できない出力に対しては deprecated とし、新コードでは正の `WithExecMaxBytes` / `LogsOptions.MaxBytes` または `ExecTo` / `LogsTo` を使う。

`LogsOptions.Tail` は backend の行単位の末尾(Docker は `--tail`、Apple は `-n`)で、`Since` は backend の timestamp filter である。`MaxBytes` はその後に適用される**先頭 byte の prefix 上限**であり、byte 単位の tail ではない。stdout/stderr の結合到着ストリームの先頭を保持する。同じ prefix ポリシーを `WithExecMaxBytes` と `LogsTo` にも適用する。wait 失敗時のログ診断だけは、直近の診断を残すため意図的に異なり、backend の bounded log tail(Docker は `--tail`、Apple は `-n`)の末尾 1MiB を保持する。旧 unbounded reader は stdout の後に stderr を連結する。bounded/streaming capture は観測した到着順を使う。

正の制限値は stdout と stderr の合計に適用する。保持上限に達した後も CLI 子プロセスは排水され続けるため、pipe が詰まって停止しない。bounded reader は `Truncated() bool` を提供し、保持したデータを返した後の terminal read error として `ErrOutputTruncated` を返す。`OutputStats` は破棄されたデータを含む観測バイト数と truncation を表す。`FollowLogs` は長期ストリームであり、byte 上限を意図的に設けない。sink の書き込みエラーは成功結果に変換せず、`RunTo`、`ExecTo`、`LogsTo` は CLI の終端エラーを保持する。bounded snapshot API は infrastructure、cancellation、launch、missing-container エラー時も partial reader と truncation state を返す。

wait adapter は既定では `ForExec` の出力を `ExecTo` で `io.Discard` へ送り、失敗診断のログだけを backend の bounded tail の末尾 1MiB として redact して保持する。出力 matcher が設定された場合は任意の `wait.ExecOutputTarget` として `ExecCommandOutput` を提供し、`WithExecMaxBytes` で保持する先頭を 64KiB に制限する。CLI runner は `ExecTo` と `LogsTo` で `RunTo` による直接 streaming を提供する。旧 `Run` しか実装しない runner はそれらの method で互換 adapter を使い戻り値をバッファするが、`Run` が戻る前に大きな slice を作るため peak memory の上限は保証できない。大きな出力の integration test は bounded forwarding と draining を確認するだけで、peak host memory を測定するものではない。RSS の測定には外部 sampler が必要である。

`LogsOptions` は `Tail`、`Since`、`Timestamps`、`MaxBytes` を持つ。Go の構造体にはフィールドを追加しても旧 unkeyed literal を維持する仕組みがないため、この pre-1.0 リリースでは source break を明示的に受け入れる。呼び出しは keyed `LogsOptions` literal へ移行する。微妙に異なる二重の options 表現を維持するより、この選択の方が明確である。internal CLI diagnostic はさらに別で、各失敗 invocation の `CLIError` には分類用の末尾 stderr ウィンドウを有界に保持し、描画時に秘匿化したうえで末尾最大 64KiB を出力する。`Run` の全量出力と caller-owned `RunTo` sink の動作は変えない。

## 接続エンドポイントの設計

testcontainers の Docker 実装ではコンテナポートをホストのランダムポートへ公開し、`localhost:<mapped>` へ接続する。
Apple Container ではこの方式を既定にしない。

Apple Container では、`Host` は inspect の最初の `status.networks[].ipv4Address` から CIDR サフィックスを除いたコンテナの実 IP を返し、`MappedPort` はコンテナポートをそのまま返す。Docker は代わりに公開 host endpoint を既定にする。local daemon は loopback に publish し、検出された remote daemon は remote-safe な binding を使う。Apple の direct-IP を既定とする理由は三つある。

- Apple Container にはランダムポート割り当てがない。 ホストポートを自前で確保すると「空きポートを探してから起動する」までの競合が生じる（container-rs も同じ制約を持つ）。直接 IP 接続なら ホストポートを消費しないため、この競合が起きない。
- ホストポート衝突がないので、テストの並列実行を無制限に拡張できる。
- ポート転送プロキシを経由しないため、転送実装の不具合（大きな転送が途中で切れる事例が報告されている）の影響を受けない。

ローカルの Docker daemon でクライアントが `localhost` を要求する場合、またはコンテナ IP に到達できない構成では、`WithPublishedPort("127.0.0.1:15432:5432")` のように明示的に公開する。この loopback example は local-only であり、non-loopback の `DOCKER_HOST` では loopback binding を reject する。host IP を省略すると spec はそのまま渡され全インターフェースに bind されるため、ローカルテストでは loopback の host IP を付ける。検出した non-loopback `DOCKER_HOST` デーモンでは remote-safe な binding と endpoint を使う。公開すると `Host` は指定したホストアドレスを、`MappedPort` はホストポートを返す。`Host`、`Endpoint`、`MappedPort`、`ContainerIP` の解決は、同一性を検証した動的 inspect を短い（約 1 秒）TTL で `Shared()` handle 間でも共有し、readiness の 100ms ごとの retry で毎回 inspect しないようにする一方、stale なネットワークとポートデータは無期限には保持しない。利用可能な IP（direct-IP）や host binding（published-port）が無い不完全な結果は cache hit にしない。`State` は常に再 inspect し、lifecycle の fail-fast を遅らせない。

`MappedPort` と `Endpoint` は、`WithExposedPorts` で宣言したポートと明示的に公開したポート、または利用できる host binding がないポートを `ErrPortNotExposed` にする。
宣言は wait strategy にも使われる。`ForExposedPort` は最初の exposed TCP port を使い、TCP の exposed 宣言がなければ最初の published TCP port を選ぶ。`Target.Endpoint` の空 port も同じ TCP 宣言を選ぶ。

不変な同一性情報（UID、イメージ、ラベル）は検証後にキャッシュし、動的なネットワーク、IP、ポート束縛は上記の短い TTL で endpoint 読み取りに使い、`State` は呼び出しのたびに再 inspect する。Docker が
複数 network を報告し top-level address がない場合、network 名の辞書順で最初に見つかる
空でない IP address を使う。
Docker の `host` と `none` モードは、このライブラリが管理するポート束縛を
作成できません。
`Internal: true` または isolated bridge gateway mode の外部遮断
ネットワークも、同じ endpoint 契約の対象です。
明示的に指定した default 以外の network では、`Run` は image やコンテナを
操作する前に指定 network を inspect し、これらの network と
`WithExposedPorts` または `WithPublishedPort` を組み合わせた場合は
`*ConfigError` を返します。
`host` と `none` の publish 組み合わせは起動前に拒否されます。

ポート指定なしの host モードは利用できます。
`Host` はクライアントから見たデーモンの host を返しますが、
`MappedPort` と `Endpoint` は host namespace のサービスポートを推測しません。
none モードには到達可能な host がないため、`Host` は
`ErrNoReachableHost` と一致するエラーを返します。
endpoint 解決は、要求した publish 文字列ではなく、要求した mode と inspect
の実際の network mode、host binding を照合します。
実行時の network 不一致は `ErrNetworkMismatch` で判別できます。

`WithNetwork` を省略した場合は `--network bridge` を合成せず、daemon の
platform default (Linux では `bridge`、native Windows では `nat`) に委譲します。
inspect の特別な `HostConfig.NetworkMode == "default"` は
`NetworkSettings.Networks` の具体的な network 名と照合するため、既存の
default コンテナを再利用できても、省略指定を `host`、`none`、任意の名前付き
network の wildcard にはしません。
daemon の server OS から authoritative な platform default も取得するため、
Linux の user-defined `nat` や Windows の user-defined `bridge` を default と
誤認しません。identity を取得できない場合は `ErrNetworkMismatch` で fail closed
します。

Docker の handle は `docker run --detach` が返した immutable な container ID
を保持します。Host、endpoint、lifecycle、reuse の inspect はその ID を対象
にして返された identity を検証します。network、IP、port binding は dynamic
data であり、操作ごとに更新されます。cache するのは UID、image、label などの
immutable identity だけです。

IP アドレスは `netip` で正規化します。
展開した IPv6 loopback や `::` は Docker inspect の出力と正しく
一致し、unspecified IPv6 bind はアドレスファミリーを保つ `::1` に
解決します。
リモートデーモンで loopback 束縛を inspect した場合は
`ErrEndpointUnreachable` を返します。
remote host へ書き換えても、デーモン側の loopback には到達できないためです。

`MappedPort` と `Endpoint` は、`WithExposedPorts` または
`WithPublishedPort` で宣言のないポート、および利用可能な host binding の
ないポートに対して `ErrPortNotExposed` を返します。
宣言は待機戦略(ForListeningPort の既定ポートなど)にも使います。

### Reuse の network 互換性

Docker の `WithReuse` は、image、宣言済み port、`WithNetwork` の network
identity を比較します。
`WithNetwork` 省略時の identity は daemon の platform default であり、
inspect の `default` mode を実際の network 名 (`bridge` または `nat`) と
照合します。
`host`、`none`、名前付き network の wildcard ではありません。
互換性チェックは inspect の観測に対して行い（flight の leader は ensure の
観測を使い、waiter は自分で再 inspect します）、handle を返す前にも再検証
します。最終検証は約 1 秒の動的 inspect TTL 内の同一性検証済み観測を
受け入れます。wait 後は wait の最後の lifecycle 観測（同じウィンドウ内の
より前の probe でも可）を、wait がなければ `WithFiles` のコピーが走って
おらず ensure の観測がウィンドウ内にある場合だけ再利用し、それ以外は
immutable Docker UID で再 inspect します。
inspect に network mode が無い場合も互換性なしとして拒否します。
リモートデーモンの既存 loopback binding は
`ErrEndpointUnreachable` として拒否します。
`WithMemory`、user、working directory、entrypoint、cmd、mounts、custom labels、read-only root filesystem、init、DNS server のリスト、stop signal は作成時の fingerprint と比較し、不一致なら `ErrReuseMismatch` を返します。
`WithReuseEnvFingerprint` を指定しない限り、`env` の差は attach 時に無視します。

## 待機戦略

Apple Container にはヘルスチェックも wait コマンドもないため、起動完了の判定はすべてクライアント側で行う。
`wait` サブパッケージは次の戦略を提供する。

- `wait.ForLog(pattern)`：`FollowLogs` のストリームを読み、部分文字列（`AsRegexp` による正規表現も可）が現れるまで待つ。照合は行単位で行い、`WithOccurrence(n)` で出現回数を指定できる。ストリーム方式なので poll 方式ではない。1 MiB を超える行があっても待機全体は終了せず、先頭と末尾の各 512 KiB だけを照合して中央をスキップし、後続の行を読み続ける。中央をまたぐ一致は観測されない。1 MiB 超の行に対する正規表現では、スキップした中央に依存しうるアサーションを含む場合に限り、ウィンドウの内側境界に触れる一致を無視する（先頭ウィンドウの末尾では `$`、`\b`、`\B`、末尾ウィンドウの先頭では `^`、`\b`、`\B`）。1 行のログでは先頭の `^.*` と末尾の `.*$` は常に真なので冗長であり、境界フィルタの条件にしない。先頭ウィンドウの一致が内側境界に達した場合、同じ一致が中央をまたいで続く可能性があるため、末尾ウィンドウの最初の一致は数えない。
- `wait.ForListeningPort(port)`：解決したエンドポイントへの TCP 接続と、対応する target ではコンテナ側の LISTEN 状態を確認する。`WithHostOnly` でコンテナ側の確認を省略できる。
- `wait.ForExposedPort()`：最初の exposed TCP port を使い、TCP の exposed 宣言がなければ最初の published TCP port を選ぶ。
- `wait.ForHTTP(path)`：解決したエンドポイントへ HTTP リクエストを送り、ステータスが条件（既定は 2xx、`WithStatusCodeMatcher` または単一コードの `WithStatusCode` で変更可）を満たすまで待つ。`WithPort` と `WithMethod` で対象を指定し、`WithBody` で各 poll のリクエストボディを送る。`CHANGELOG.md` の `0.3.0` 節には `WithHeaders`、`WithHeader`、`WithBasicAuth`、`WithTLS`、`WithTLSConfig`、`WithHTTPClient` も記載されている。これらは `v0.2.0` にはなかった。受理したレスポンスボディは `WithResponseMatcher` で最大 64KiB まで判定でき、false なら再試行する。`WithAllowInsecureTLS` はテスト専用で、`TLSClientConfig.InsecureSkipVerify` を設定して証明書検証を無効化する。`WithFollowRedirects(false)` は `http.ErrUseLastResponse` を返す `CheckRedirect` を設定し、リダイレクト応答自体を検証する。`WithRequestTimeout` は startup timeout とは独立に 1 リクエストの期限を設定する。
- `wait.ForHealthcheck()`：Docker の `HEALTHCHECK` が healthy になるまで待つ。`starting` の間は poll を続け、既定では `unhealthy` は終端エラーになる。`WithFailOnUnhealthy(false)` を指定すると `unhealthy` を一時状態として扱い、healthy に回復するかタイムアウトするまで poll を続ける。`HEALTHCHECK` を持たないイメージは `*wait.ConfigError` で即座に失敗し、Apple バックエンドはコンテナ作成前にこの戦略を拒否する。
- `wait.ForExec(cmd)`：バックエンド CLI でコマンドを起動し、終了コード（既定は 0）が条件を満たすまで待つ。各試行の timeout は poll interval から 1〜5 秒の範囲で導出し、`WithExecTimeout` で上書きできる。`WithResponseMatcher(func([]byte) bool)` と `WithOutputContains` を指定すると、終了コードの受理後にコマンド出力も判定する。これらは任意の `wait.ExecOutputTarget` インターフェースを使い、実装しない target には `*wait.ConfigError` を即座に返す。container adapter は最大 64KiB の出力を保持する。matcher を指定しない場合、出力は従来どおり破棄される。`WithUser`、`WithWorkDir`、`WithEnv` は readiness コマンドの実行コンテキストを設定し、任意の `wait.ExecOptionsTarget` インターフェースを使う。実装しない target には `*wait.ConfigError` を即座に返し、環境変数の値は診断時の redaction 対象として登録される。
- `wait.ForExit()`：ワンショットコンテナの停止を待つ。既定では終了コード 0 を受理し、それ以外は即座に失敗する。`WithExitCode` は単一のコードを受理し、`WithExitCodeMatcher` は判定自体を置き換える。任意の `wait.ExitCodeTarget` インターフェースを poll するため、カスタム target はこれを実装する必要がある（container adapter は 1 回の新しい inspect から状態と終了コードを返す）。停止しているがバックエンドが終了コードを報告しない場合は、0 とみなさず即座に失敗する。`ForExit` はマイグレーションや seed 投入などのジョブ向けで、長時間稼働するサービス向けではない。`ForAll` と `ForAny` は各子戦略の成功後にコンテナが Running であることを要求するため、`ForExit` は合成せず単独で使うこと。
- `wait.ForFunc(fn)`：poll ごとに `fn(ctx, target)` を呼び、nil で準備完了とする。非 nil エラーは再試行し、timeout 時には最後のエラーを報告する。`context.Canceled` を包むエラーや、`ErrInvalidConfiguration` など恒久エラーとして分類されるエラーは即座に待機を終える。試行ごとの deadline エラーは再試行する。コンテナの終了そのものをコールバックで観測したい場合は `WithExitCheck(false)` で stopped コンテナのガードを無効化できるが、これは ForFunc 自身の poll に限られる。`ForAll` / `ForAny` は実 target に対して独自の lifecycle monitor と最終チェックを実行するため、合成戦略の中ではコンテナ終了時に失敗する。終了を観測する ForFunc は合成せず単独で使うこと。
- `wait.ForSQL(port, driver, dsn)`：解決した host と port に対して `database/sql` の `db.PingContext`（または `WithQuery` の readiness 文）を poll する。各試行には 3 秒の deadline を渡すため、応答しない handshake は startup budget を消費せず再試行される。`WithAttemptTimeout` はこの試行ごとの deadline を上書きする。`WithQueryMatcher` は `WithQuery` が返す行を検証し、false または再試行可能な matcher エラーなら再度 poll し、`ErrInvalidConfiguration` を包むような恒久エラーなら待機を即座に終える。パッケージは driver を import せず、呼び出し側が driver を登録して名前を渡す。未登録の driver は `Validate`（したがってコンテナ作成前の `WithWaitStrategy`）と待機開始時の両方で `*wait.ConfigError` になる。`dsn(host, port)` が試行ごとに接続文字列を作り、host に IPv6 の角括弧は付かないため URL 形式では `net.JoinHostPort` を使う。戦略は待機ごとの状態を持たないので、同じ値を並行 wait で再利用できる。DSN とパスワード由来の派生値は、その wait のエラーの redaction にだけ登録され、後から上位ヘルパーが付ける log tail は対象外である。
- `wait.ForAll(strategies...)` / `wait.ForAny(strategies...)`：戦略を合成する。子戦略は各自の設定を保持する。`CHANGELOG.md` の `0.3.0` 節に記載された公開型 `AllStrategy` と `AnyStrategy` は `WithStartupTimeout` で合成全体を制限できるが、`WithPollInterval` は公開しない。`v0.2.0` の関数は、合成全体の timeout setter を持たない interface を返す。合成 timeout が 0 または負の場合は合成全体を無制限とし、各子の timeout を適用する。


すべての葉戦略は `WithStartupTimeout`（0 は 60 秒）と `WithPollInterval`（0 は 100 ミリ秒、`ForExec` は 250 ミリ秒、`ForExit` は 100 ミリ秒から 1 秒までバックオフ）を持つ。`ForLog` の poll interval は、パターンが見つかる前にストリームが終了してから再-open するまでの待ち時間である。コンテナが stopping、stopped、paused の状態のいずれかになると、残りのタイムアウトを待たずに失敗する。created、restarting、unknown と一時的な inspect エラーは再試行し、一時的なログストリームの open と EOF は再-open する。終了コードを伴うログストリームエラーは返却する。成功マーカーは、制限時間内の最終ライフサイクル観測で `Running` が確認された場合のみ受理される。`ForLog` はワンショットジョブではなく長時間稼働するサービス向けである。`ForLog` は、再-open 時に再生されるログの共通部分を除外してから出現回数を累計する（1 MiB 超の行も保持した端のウィンドウで照合した結果を含む）。再利用でない `Run` の待機が失敗した場合はコンテナをロールバックし、上限付き log の取得が成功した場合だけ 1MiB 上限の末尾をエラーに付ける。再利用の待機失敗では共有コンテナを残す。

`ForListeningPort` と `ForExposedPort` は TCP 専用 probe です。
`ForListeningPort` は `/udp` と不正な specification を probe 前に `*wait.ConfigError`
で拒否します。`ForExposedPort` は `WithExposedPorts` で最初に宣言した TCP port を選び、
TCP の exposed 宣言がなければ最初の TCP published port にフォールバックします。
UDP だけの宣言が TCP probe に使われることはありません。

| API | TCP | UDP |
|---|---|---|
| `WithExposedPorts` / `WithPublishedPort` | 受理 | endpoint / publish 設定では受理 |
| `wait.ForListeningPort` | `PORT` または `PORT/tcp` | probe 前に `*wait.ConfigError` |
| `wait.ForExposedPort` | 最初の TCP exposed port、なければ最初の TCP published port | skip。TCP port がなければ `ErrPortNotExposed` |

strategy の契約は次のとおりです。

```text
type Strategy interface {
    WaitUntilReady(ctx context.Context, target Target) error
}
```

`Target` は `Endpoint`、`Running`、`FollowLogs`、`ExecCommand` を公開する小さなインターフェースである。
接続 strategy は `ContainerIP` ではなく解決済み endpoint を使い、Apple Container の direct IP と Docker の published port に対応する。
`Target` は従来の `Running` メソッドをカスタム戦略との互換性のために維持する。
起動中の一時状態を区別できるターゲットは、任意の `StateTarget` インターフェースも実装する。
組み込み戦略は `State` を優先し、互換性のため `Running` にフォールバックする。
port strategy は任意の `PortListenTarget` を使ってコンテナ側の LISTEN 状態を確認し、未対応の target では host 側の接続だけで判定する。
Docker のヘルスチェック待機では、任意の `HealthTarget` インターフェースも実装する。
`ForHealthcheck` はこれを実装しないターゲットに `*wait.ConfigError` を返す。
`ForExec` の出力 matcher は任意の `ExecOutputTarget` インターフェースを使い、
コマンド出力を返さないターゲットには `*wait.ConfigError` を返す。
`ForExit` は任意の `ExitCodeTarget` インターフェースを使い、完了状態を返せない
ターゲットには `*wait.ConfigError` を返す。
`ForExec` の実行オプションは任意の `ExecOptionsTarget` インターフェースを使い、
指定した user、working directory、environment に対応しないターゲットには
`*wait.ConfigError` を返す。
`container.Run` が `*container.Container` をこれらのインターフェースへ適合させる。
依存方向は `container` から `wait` だけであり、逆方向を作らないため循環参照を避ける。

## クリーンアップ

ライブラリには通常の終了、作成後の rollback、create 失敗、異常終了の
別経路がある。
各経路でエラーの見え方は異なる。

**通常の cleanup**：`Cleanup(t, ctr)` が `t.Cleanup` 経由で `Terminate` を
登録する。`TerminateContainer(ctx, ctr)` は nil 安全な defer 形式である。
caller の context を使い、`Cleanup` と `StrictCleanup` は完全な teardown を
`terminateTimeout`（既定 30 秒）で制限する。
`Cleanup` の終了エラーはテストの log に残り、`TerminateContainer` は
エラーを呼び出し元へ返す。

`Container.Kill(ctx, signal string)` は signal を 1 つだけ取る。空文字列は
既定の SIGKILL で、空でない signal は正の番号または大文字の signal 名でなけれ
ばならない。フラグ形・小文字・制御文字を含む綴りは backend 実行前に検証エラー
として拒否する。

**作成後の rollback**：再利用でない `Run` が file copy または readiness 待ちの
途中で失敗すると、作成した handle の `Terminate` を呼ぶ。削除にも失敗した場合、
返り値には元の失敗とコンテナが残ったことを示すメッセージを含める。wait の
失敗では、上限付き log の取得が成功した場合だけ log 末尾も付ける。

**create 失敗**：backend の `run` command 自体が失敗した場合、
`cleanupFailedCreate` が別の best-effort 経路で処理する。name conflict はスキップし、
この process の managed / session label を持つコンテナだけを inspect する。
creation label は存在し、この run と一致しなければならず、label がない場合や
一致しない場合は削除しない。これは replacement を防ぐ best-effort の guard で
あり、トランザクション保証ではない。lock、inspect、delete の error は `Run` の
返り値に連結されない。

**異常終了**：親 process が終了して reaper pipe が閉じられると、self-exec
した Go の watchdog が強制削除を試みる。process を終了させる未 recover の
panic、`SIGKILL`、`os.Exit` では pipe が閉じる。recover した panic では閉じない。
reaper は親が生きている間は登録を蓄積し、EOF のあとだけ削除する。reaper は
保険であり、トランザクション保証ではない。self-exec できない host には
reaper がなく、shell へ fallback せず登録を no-op にして fail-closed とする。
登録 error と各 entry の delete error は `Run` に返らない。spawn failure が
retry 上限に達した場合は一度だけ log に残り、delete failure は無視する。
各 backend 呼び出しには `exec.CommandContext` による 10–30 秒の期限があり、
reap 全体にも overall budget があり、それを超えると新規の backend 呼び出しは
発行しない。worker pool は並列度を制限し、いずれかの worker が終了すると次の
entry を開始する。budget が切れて未開始の entry が残る場合、container ID を
出さず残件数を報告する。

**reaper の報告** は `<UserCacheDir>/containergo/reaper.log` に追記される。
この file は Unix では現在の user が所有する `0600` の通常 file、Windows では
現在の logon だけを許可する DACL を持ち、64 KiB に制限される。各行の先頭には
UTC の timestamp と書き込み process の PID が付く。上限を超える報告では先に
file を切り詰めるため、それまでの報告はすべて消え、新しい報告だけが残り、
file は上限を超えない。`CONTAINERGO_REAPER_LOG` で別の出力先 path を指定
できる。報告ごとに出力先を通常 file、現在の user の所有、private な permission
として検証し、使用できない場合は stderr へ fallback せず file への報告を
捨てる。self-exec した子 process は stderr へ書き込まず（stderr は null
device）、親の stderr pipe を保持しない。size check、切り詰め、追記は file lock
で process 間で直列化される。log file は最初の報告で作成され、budget 切れの
件数と lock timeout / failure の通知を記録する。spawn give-up の通知は標準
logger へ一度出したうえで reaper log にも複製される。reap budget と worker
pool の並列度は `CONTAINERGO_REAPER_BUDGET_SECONDS`（既定 120）と
`CONTAINERGO_REAPER_PARALLEL`（既定 4）から読み、不正な値や 0 以下の値は既定へ
戻る。接頭辞のない `REAPER_BUDGET_SECONDS` と `REAPER_PARALLEL` は無視する。

**残骸の回収**：watchdog は、CI のキャンセルや `go test -timeout` などで
ローカルの process tree や runner VM が破棄された後、self-exec できない host、
または remote Docker daemon 上でローカル環境より長く残るコンテナには
動作できません。対応策は `TestMain` の前後で `Prune(ctx)` を呼ぶことです。
`Prune` は session に関係なく停止済みと created の managed コンテナを削除し、
running は残します。Docker では後述の通り managed network も削除します。
`WithPruneOlderThan(d)` は backend が報告する作成時刻が
now-d より前の candidate だけに絞り、作成時刻が不明な candidate も残します。
これにより共有 daemon や remote daemon で他の job が最近停止したコンテナを
保護できます。`WithPruneLabel(key, value)` は exact-or-presence の label filter を
追加し、Docker は `ps`、Apple は client-side で適用したうえで検証した candidate を
再確認します。`WithPruneDryRun()` は削除対象となる ID を、削除も reaper 状態の変更も
行わずに返します。これは watchdog の代替ではなく、回収のための運用パターンです。

reaper は実 CLI コンテナを非 reuse 経路で登録したときに遅延起動する。
作成するコンテナは backend create の開始前に名前と creation generation で
pre-register される。create が成功すると、ライブラリは managed / session /
creation label を検証してから Docker の完全な 64 桁 hex immutable ID を追加の
entry として登録する。名前で address する entry（Apple は常に、Docker は
`run` が ID を返すまで）は、通常の generation-checked 削除と同じ名前単位
`flock` の下で inspect・削除され、reaper は削除前に creation label を検査する。
外部 CLI による delete / recreate はこの lock を取らず、保証外である。
Docker ID entry は name lookup なしで ID により削除される。backend が解析可能な
ID を返さない場合は、name と generation の経路が削除対象として残る。

`Client.NewNetwork` が作成する Docker network は、コンテナの `rm` ではなく
`network rm` を実行する別の reaper 登録を使う。作成前に network 名と creation
generation を pre-register し、成功後はその記録を immutable network ID に置き換える。
generation entry は `network inspect` で creation label を検証し、inspect が
返した immutable ID で削除する。`Network.Remove` と成功した `Prune` の sweep は
name/generation と ID の記録を unregister する。network 作成失敗時は名前を
inspect し、その呼び出しの managed と creation label が一致する network だけを
削除する。cleanup の失敗は `*NetworkCleanupError`（`ErrCleanupFailed` に一致）
として元の error に連結される。コンテナと network の reaper は EOF で同時に
起動する別々の子プロセスなので、network の子プロセスは Docker が active
endpoints を返す間、コンテナの子プロセスが削除を終えるか reap 予算が尽きるまで
`network rm` を再試行する。再試行は worker slot をすべて解放した後の後続パスで
指数的なバックオフを伴って行い、network の重複 entry は immutable network ID で
重複排除するため、使用中の network が無関係な entry を枯渇させない。
Apple Container は managed network を作らないため network の reaper entry を
持たない。

現在の reaper は inspect output をメモリ上で解析し、raw JSON を disk へ
書きません。旧バージョンは namespace のない `mktemp` file を使っていたため、
inspect 中に reaper が kill されると環境 data を含む file が残る可能性が
あります。旧バージョンの file を扱う場合は、container-go と reaper の
process をすべて停止し、実効のユーザーごと `TMPDIR` でメタデータだけを列挙し、
そのユーザーと該当時間帯の通常ファイルに範囲を絞ります。ファイル内容を表示・
grep したり、シンボリックリンクを追跡したり、broad recursive delete を実行
しないでください。該当実行に確実に帰属するファイルだけを削除し、inspect output
に含まれた可能性がある認証情報はローテーションしてください。

**セッションラベル**：作成するコンテナには次のラベルを付ける。

- `com.github.hirokazumiyaji.container-go`：`true`（管理対象の印）
- `com.github.hirokazumiyaji.container-go.session`：プロセスごとのランダム ID
- 作成世代ラベルと、Reuse 時の再利用グループラベル

managed な Docker network は同じ managed・session・creation label を持つ
（reuse label はない）。custom label は `WithNetworkLabels` で渡す。

Apple CLI にはラベルフィルタがないため、孤児の掃除は `container ls -a --format json` をクライアント側で絞り込んで行う。`Prune(ctx)` は現在の backend の managed filter が選ぶコンテナを削除する。Apple は stopped と created 状態を選ぶ。Docker は exited、dead、created 状態を選ぶ。running 状態は選ばない。Apple では、各 candidate は削除前に安定した名前単位 lock の下で再 inspect され、世代、session、管理対象ラベル、および stopped または created 状態が再確認される。

Docker では、コンテナの削除後に managed network を list し、fresh な inspect で
managed と creation label を検証し、endpoint が接続しておらず残っているどの
コンテナからも参照されていない network（endpoint がまだ接続されていない
created コンテナを含む。`ps --all --filter network=<name>` で確認）を対象にする。
同じ prune pass で
削除対象に選ばれたコンテナはこの参照確認では無視するため、dry-run は実際の
prune と同じ network 候補を返す。
作成から既定の最小 prune 経過時間（10 分）未満の network は、作成直後から最初の
コンテナ接続までの間を保護するため残す。そのうえで残りを immutable ID で削除する。
network の sweep は `WithPruneOlderThan`、
`WithPruneLabel`、`WithPruneDryRun` に従い、削除した network ID をコンテナ ID と
合わせて返す。per-network の inspect・コンテナ参照クエリ・削除が失敗した場合は
その network だけを残し、残りの候補を確認し続け、全体の prune context が終了した
ときだけ止まる。error は収集して削除済み ID と連結して返す。

package レベルの `Prune` は backend 中立の `PruneOption` だけを受け付け、Docker target の option を持たない。特定の Docker daemon や context を対象にする場合は、`WithClientDockerHost` または `WithClientDockerContext` で `Client` を作り、`Client.Prune` を使う。`Pull` は pull 固有の target option (`WithPullDockerHost`、`WithPullDockerContext`) を維持するが、`Client.Pull` は Client が target を固定するためこれらの上書きを拒否する。

`CONTAINERGO_KEEP=1` はプロセス全体の診断用フラグである。`Cleanup` と
`TerminateContainer` による自動削除、リーパー登録を省略し、作成失敗、
`WithFiles` コピー失敗、wait strategy 失敗時の自動 rollback を抑制して、
調査のためにコンテナを残す。明示的な `Container.Terminate` と
`Network.Remove` は抑制されず、`Prune` や `PruneReuseGroup` は引き続き
コンテナと managed network を削除できる。`WithReuse` の置換ルールも
変わらないため、条件に一致した stopped または stale created な reuse
container は削除・再作成される。この変数をグローバルな削除ロックと
して扱わない。

匿名ボリュームは `--rm` でも残るので、ライブラリは匿名ボリュームを作らない。ボリュームを使う場合は名前付きで、そのライフサイクルは呼び出し元に委ねる。bind source は host OS の path 構文を使うため、ローカル Docker daemon では Windows の host path も受け付ける。remote Docker daemon への bind mount は、daemon が source path を自分の host で解決するため `ErrUnsupportedCapability` で拒否する。

## Reuse

`WithReuse` は安定した `WithName` に対する `Run` を get-or-create にする。共有は同じ host の process 間で行う。既存コンテナは managed marker、`WithReuse` marker、有効な creation generation、および Docker では有効な immutable UID を持つ必要があり、各呼び出しは自分の wait strategy を再実行する。停止済みコンテナ、または start 失敗が報告された（0 でない exit code または Docker の `State.Error`）か作成時刻から 30 秒の猶予を過ぎた created コンテナは、これらの ownership check と image check に合格した場合だけ削除・再作成の対象になる。新しい created コンテナは起動するまで poll する。image 互換性は元の mutable tag ではなく解決済み digest / image ID で判定し、Docker では要求した network identity も一致する必要がある。reuse は handle を返す前に再検証し、Docker は immutable UID、Apple は creation generation を再確認するため、wait 中の置き換えは adopt せず error になる。最終検証は約 1 秒の動的 inspect TTL 内の同一性検証済み観測を再利用する。wait 後は wait の最後の lifecycle 観測（同じウィンドウ内のより前の probe でも可）を、wait がなければ `WithFiles` のコピーが走っておらず ensure の観測がウィンドウ内にある場合だけ再利用し、それ以外は再 inspect する。flight の leader は ensure の image 解決と inspect 観測を再利用し、waiter だけが再解決・再 inspect する。port 互換性は backend ごとに異なる。Docker は `WithExposedPorts` の自動公開 binding と明示的な `WithPublishedPort` binding を比較する。Apple は明示的な published binding を比較するが、library の Apple inspect model に `WithExposedPorts` の宣言が残らないため、その宣言は比較できない。Apple の各呼び出しは自分の exposed-port 宣言を共有コンテナ IP へ使う。宣言を分離したい場合は名前を変える。`WithFiles` は attach caller を含むすべての caller でコピーされ、attach 時のコピー失敗は共有コンテナを削除せずエラーを返す。`PullAlways` は attach 前にも各 caller で実行される。`Container.Created()` はその呼び出しが generation の作成を所有するかを返し、`Reused()` はその逆を返す（`Shared()` も引き継ぐ）。`WithReuse` で共有 flight の leader が結果を受け取った場合はその leader が作成を所有する。leader が flight 完了前にキャンセルされた場合は、その generation を受け取った最初の残りの caller が作成を引き継いで `Created` を報告し、attach した caller は `Reused` を報告する。leader が flight 完了後に作成未所有のまま離脱した場合、または受け取る caller が誰も残っていない場合は、作成済み generation を flight entry の削除前に `cleanupReuseCreate` で破棄するため、後続の `Run` が新しい generation を作成して `Created` を報告する。作成を所有する caller が handle を返す前にキャンセルされた場合も、その generation を best-effort で破棄する。`CONTAINERGO_KEEP=1` はこれらの generation を調査用に残し、破棄に失敗した場合はそれを観測した caller に `CleanupError` として報告される。`WithPostReadyHook` は全 caller の readiness 後に実行され、作成者の失敗時はその generation を破棄する。attach caller は作成者のフック完了と同期しないため、caller 間の初期化は冪等にするか readiness で検出する。`WithMemory`、user、working directory、entrypoint、cmd、mounts、custom labels、read-only root filesystem、init、DNS server のリスト、stop signal は作成時に予約ラベルへ保存した fingerprint と比較し、不一致なら `ErrReuseMismatch` を返す。省略した設定と reuse group も一致する必要があり、fingerprint のない既存コンテナへ attach するには再作成が必要となる。`WithReuseEnvFingerprint` を指定しない限り、`env` の差は attach 時に無視する。分離が必要なら異なる名前を使う。`CONTAINERGO_KEEP=1` はこの reuse rule を変えない。条件に一致した stopped または stale created な reuse container は削除・再作成され、`PruneReuseGroup` はその group を削除できる。

Apple では delete 前に fresh inspect を行い、inspect と delete を `<UserCacheDir>/containergo/locks` 内で、コンテナ名を固定数のハッシュバケットへ割り当てた名前単位 `flock` で直列化する。lock file は名前ごとに増えず、world-writable な一時ディレクトリの固定パスにもならない。バケット衝突は無関係な名前を直列化するだけで、排他の保証は弱めない。ただし衝突した reaper は無関係な作成を待つため、lock 待ちの上限に達するとその削除を次回に回すことがある。reaper は同じ lock を使い、現在ユーザー所有の 0600 通常ファイルではない lock file を拒否する。別の `HOME` や `XDG_CACHE_HOME` で解決される cache ディレクトリが異なるプロセスは、同じ lock 名前空間を共有するために `CONTAINERGO_LOCK_DIR` を同じパスへ設定する必要がある。同じ host で本ライブラリの generation-checked `Terminate` と failed-create cleanup、Apple の `Prune` と `PruneReuseGroup`、および名前で address する reaper entry は名前単位 `flock` で保護される。外部ツールによる同じ窓の delete / recreate は保証外である。Docker の handle は `docker run` が出力した、または inspect で検証した完全な不変 `Id` で削除するため、同じ名前の置き換えとは delete target の ID が一致しない。Docker のすべての backend operation はその immutable ID を使い、inspect parser は要求した ID や name に一致しない object を拒否する。これらは別の保護であり、reuse は backend CLI を直接使う信頼できない process に対する一般的な fail-closed 保証ではない。

pull flight がまとめるのは *並行* 呼び出しだけである。完了するとエントリは
削除されるため、前の `Run` が終わったあとの `Run` は再び image を inspect
する。これは安全側の既定であり、2 つの `Run` のあいだにストアから image が
消えることがある。そのため `Run` は毎回存在確認の daemon round trip を払い、
ストアが実行中安定している呼び出し側は `WithImagePresenceCache(ttl)` でそれを
省ける。返された Option がキャッシュを所有するので、呼び出し側はその
Option を `Run` 間で再利用する必要がある。新しい呼び出しは空のキャッシュを
作る。キャッシュするのは "present" の答えだけである。不在をキャッシュすると、
それが引き起こした pull で無効化する必要が出る。キーは backend、image store
（Docker では client-config env）、image、platform であり、これらのストアは
独立している。Docker の `PullNever` は常に inspect する。契約は image 不在で失敗する
ことなので、キャッシュされた答えをその確認の代わりにしてはならない。

## セキュリティ設計

外部プロセスを起動するライブラリとして、次の原則は security boundary を表す。現在の reaper は inspect output をメモリ上で解析し、raw JSON を staging しない。旧バージョンの staging file は後述の cleanup 手順の対象であり、それらの環境では end-to-end の no-leak 保証にはならない。

**シェルを経由しない**。
すべての CLI 呼び出しは `exec.Command` に引数配列を渡す形で行い、シェル文字列を組み立てない。
コンテナ ID は watchdog へ標準入力のデータとしてのみ渡し、self-exec した子プロセスがメモリ上で解析する。
リーパーは name-addressed entry を共有の generic `nameRE`
`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$` で検証し、Docker の 64 桁 16 進数 ID も受け付ける。
この shared guard は Apple の契約全体ではない。`appleEngine.checkConfig` がコンテナ作成前に Apple 固有の 2〜63 文字の `appleContainerNameRE` を適用する。
二重の防御により、ID 経由のコマンド注入を成立させない。

**環境変数を argv に載せない**。
`--env key=value` を使うと、値がプロセス一覧(`ps`)から他ユーザーにも見える。
データベースのパスワードなど秘密情報を渡せるよう、Unix では正規化済みの `os.UserCacheDir()` 配下に、所有者が現在のユーザーでモードが 0700 のディレクトリを作り、0600 の env ファイルを書く。
既存の symlink 祖先は一度だけ解決し、`..` と書き込み可能な信頼できない祖先は拒否する。
`TMPDIR` は信頼境界に置かない。
24 時間経過した staging ディレクトリだけを age で回収し、marker 作成後に lock を作る途中で終了した状態や tombstone 化した部分削除は自動修復する。
初期化済みディレクトリは age ではなく backend 呼び出し中ずっと保持する書き込み側ロックで生存を判断する。
不正な marker、置き換えられたディレクトリ、許可されない子がある場合は fail closed とし、利用者が内容を確認して手動で削除する。
cleanup 失敗は返し、deferred retry する。
Windows は別の基盤を使い、Unix の staging/tombstone の仕組みを持たない。
ルート、各環境ディレクトリ、各ファイルを現在のログオン(および Administrators と LOCAL SYSTEM)だけに許可した保護 DACL で直接作成し、パス構成要素が reparse point なら fail closed とする。
root と writer のロックには `LockFileEx` を使う。
staging 名、tombstone への置き換え、pending cleanup 状態はない。
所有者は writer lock を保持したまま env ファイルと marker を削除し、`.lock` を最後に削除してから空ディレクトリを削除する。
stale scan は解放済みの writer lock を所有者の死亡とみなし、DACL、marker、想定される子を再検証してから回収する。
writer lock が作られる前にクラッシュしたディレクトリは env ファイルを持ち得ず、同じ 24 時間の age gate の後だけ回収する。途中までの marker は削除可能として扱う。
削除は逐次実行し、最初の失敗で止める。env ファイルの削除が一時的に失敗した場合は marker と writer lock を残す。
所有者は再試行中も writer lock を保持し、再試行を諦めた時点(再試行不可の失敗、または有界の再試行予算の使い切り)で lock を解放する。ディレクトリは通常の形(env ファイルが残る場合は有効な marker もある)のままなので、同一プロセスでも別プロセスでも次の scan が回収できる。
scan 側は一時的な失敗を skip して次回の scan に回す。
cleanup は一時的な sharing violation / access denied を有界の指数バックオフで再試行する。

**入力を検証する**。
コンテナ名は前述の名前規則、ラベルキーは CLI と同じ Docker/OCI 形式、ポートは数値範囲とプロトコル(`tcp`/`udp`)、コピー対象のパスは `/` 区切りの POSIX 絶対パスでバックスラッシュを含まず、有効な UTF-8 であることを、CLI へ渡す前に検証する。環境変数キーは空でない有効な UTF-8 で、`=`、Unicode 空白、制御文字、先頭 `#`、先頭 BOM を含まない。値は有効な UTF-8 で、Unicode 制御文字、NUL、CR/LF、U+2028、U+2029 を含まない。制御文字でない Unicode、空白、`=` は値として許可する。制御文字(タブを含む)や不正な UTF-8 を、バックエンドが受け付ける場合でも行区切り env ファイルへ書かないという意図的な互換性変更である。CLI 側にも検証はあるが、ライブラリ側で先に落とすことでエラーメッセージを明確にし、将来の CLI 側検証の変化にも依存しない。 `appleEngine.checkConfig` は image 解決前に platform、name、network、memory、publish の backend 固有制約も適用し、公開 `Pull` も同じ検証を通る。

**認証情報を扱わない**。レジストリ認証はバックエンド CLI に委ねる。Apple Container では `container registry login`、Docker では `docker login` を使う。ライブラリに認証情報を入力する経路はない。

**汎用ログ注入 API はない**。公開 API に汎用ロガーフックはない。テスト専用の `WithTestLogger` は `t.Logf` へ転送するだけで、backend のコマンドデータを任意の sink へ公開しない。`CLIError` は診断用に失敗したコマンドの引数と上限付き stderr を提供するが、環境変数の値は一時 env ファイルにあり argv には現れない。watchdog は起動を繰り返し失敗した場合のメッセージを含め報告を Cleanup 節で説明した private な reaper log file へも書き、spawn give-up の通知は標準 logger へも一度出す。

**診断の redaction は有用な情報を残す**。redaction の対象は認証情報と caller の secret に限定する。コンテナ名（自動生成の `containergo-<hex>` を含む）、ポート仕様、HTTP のリクエスト metadata、`ForLog` の pattern、組み込み `wait.ConfigError` の値は表示したままにして、失敗したコンテナ、probe、設定を特定できるようにする。コンテナ名とポート仕様の検証エラーも同様に、非秘密の入力値を `ValidationError.Value` とメッセージに残す。環境変数の値、ラベルの値、ヘッダ、secret 名の query parameter の値、リクエスト body、username と password、mount / file の path、Docker target の設定は secret として登録し、環境変数と認証情報の値は強制置換する。exec argv、コンテナの command 引数、entrypoint、user、working directory、network、4 byte 未満の短い値は token 境界でのみ照合するため、`sh`、`node`、`1` のような値が backend のメッセージ中の `shutdown`、`nodejs`、`connection` を書き換えない。Client の target redaction と Docker endpoint 解決エラーにも同じ短い値の境界規則を適用する。このトレードオフは明示的であり、区切り文字のない長い token に埋め込まれた secret や、語文字に隣接した短い値は表示されたまま残ることがある。また 4 byte 未満の値は境界一致のみの test logger では無視される。`WithWaitStrategy` の検証失敗は `Option: "WithWaitStrategy"` を持つ `ValidationError` として返し、エラー全文を secret 扱いするのではなく `wait.ConfigError` の値と理由を表示する。

**旧バージョンの reaper staging ファイル**。
現在の reaper は inspect 出力をメモリ上で解析して処理し、raw inspect ファイルを
作成しません。変更前のバージョンは名前空間もない `mktemp`
ファイルを使っていたため、inspect 中の reaper が kill されると環境値を含む
ファイルが残る可能性があります。その名前から本ライブラリのファイルとして
安全に特定することはできません。運用者はまず container-go と reaper の
プロセスをすべて停止し、実効のユーザーごと `TMPDIR` でメタデータだけを列挙して、
そのユーザーと該当時間帯の通常ファイルに範囲を絞ります。ファイル内容を表示したり、
シンボリックリンクを追跡したりしないでください。該当実行に確実に帰属するファイル
だけを削除してください。temp ディレクトリ全体の再帰削除は安全ではありません。
inspect 出力に含まれた可能性がある認証情報はローテーションしてください。stale
ファイルを削除しても secret は失効しません。

**create 前の image identity を固定する**。
`PullMissing` と `PullAlways` は local store を準備した後にも image inspect を行い、解決した immutable identity を backend の `run` に渡す。
Docker は repository が一致する registry digest を優先し、取得できない場合は inspect した local image ID にフォールバックする。
別の repository の `RepoDigests` を持つ local alias も同じ local ID で実行し、明示的な pinned repository / digest の conflict だけを mismatch として扱う。
Apple Container は root image descriptor を run / reuse の identity として使い、指定した platform の variant は別の検証情報として保持する。
Apple が未指定の入力を custom default registry へ解決した場合、backend が報告した canonical repository を run 参照と identity 比較に保持する。
descriptor が利用可能な ID だけの record は digest 参照に正規化する。
この処理は inspect 後の local tag 再割り当てが create 対象を変えることを防ぐ。
ただし、mutable tag の pull から inspect までの操作を原子化するものではない。
呼び出し側の Apple `name@digest` と `name:tag@digest` は pinned として扱い、`WithAllowMutableImageTag` を指定しても mutable へ降格させない。
利用可能な identity を返さない backend version では既定で `ErrImageIdentityUnavailable` を返して fail closed する。
repository の provenance がない bare digest は identity として扱わず、bare Docker image ID は inspect がその local ID を検証した場合だけ受け入れる。

Apple Container の `run` に `--pull=never` はないため、pinned Apple reference を `container run` に渡す前に、すべての pull policy で local store にあるかを確認する。
存在せず選択した policy が fetch を許可する場合は exact digest を明示的に pull して再検査し、`container run` の暗黙の fetch は許さない。
local に存在しないことが確認された場合は `ErrImageIdentityNotLocal`、成功した inspect が repository-bearing digest または検証済み local ID を返さない場合は `ErrImageIdentityUnavailable` を返す。
addressability check の transport、permission、cancellation エラーは operational error として返し、mutable fallback の根拠にしない。
`WithAllowMutableImageTag` は identity が取得できない、または resolved reference が local にない mutable input の明示的な互換 fallback であり、identity の保証ではない。
呼び出し側の repository digest、bare digest、Docker image ID を mutable tag に降格させることもない。
local build の Apple image で local digest 参照がない場合は、この明示 fallback が必要になることがある。

Apple は単一 manifest の周囲に local index を合成することがある。
この root は local store の content address として存在するが、`name@digest` で registry から取得できるとは限らない。
そのため resolver は synthetic root を無条件に exact pull しない。
local に addressable な tag または alias を使うか、`WithAllowMutableImageTag` による明示的な fallback を要求する。
新規作成直後の Apple container は `container run` の後に再 inspect し、root、platform、選択された variant が異なる場合は `Run` や reuse が返す前にロールバックする。

## パフォーマンス設計

**子プロセス数を最小にする**。作成と起動はバックエンドの `run --detach` 1 回で行う。不変な UID、イメージ、ラベルの同一性は検証後にキャッシュする。`Endpoint`、`Host`、`MappedPort`、`ContainerIP` は短い（約 1 秒）動的 inspect スナップショットを再利用する。これは wait パッケージのライフサイクル照会（最大 1 秒に 1 回）に揃え、接続 readiness の 100ms ごとの retry で毎回 CLI を起動しないためである。作成後の所有検証 inspect はこのスナップショットも埋める。初回の wait probe と composite の monitor は、直近の Running ライフサイクル観測を短い（約 100ms）窓の間再利用できる。葉戦略の final check は常に再 inspect し、composite の final check は子自身の final check が記録した直近の Running 観測だけを再利用して、それ以外は再 inspect する。これにより readiness probe の成功中に停止したコンテナは検出される。created などで利用可能な IP や host binding が無い結果は cache hit にしない。`State` は常に再 inspect する。reuse 後の検証は同じ約 1 秒のウィンドウ内の同一性検証済み観測だけを再利用する（wait 後は wait の最後の lifecycle 観測、wait なしでは `WithFiles` コピーがなく ensure の観測がウィンドウ内の場合のみ）。それ以外は再 inspect する。flight の leader は ensure の image 解決と inspect 観測も再利用するため、wait なしの attach はコンテナ inspect 1 回と image inspect 1 回（Apple の pinned-reference addressability inspect を除く）で済み、waiter だけが再解決・再 inspect する。これにより公開ポートを不変扱いせず、stale なネットワーク／ポートデータを無期限に保持することもなく、子プロセス数を抑える。

**接続で確認できる待機は接続で行う**。`ForListeningPort` と `ForHTTP` は解決したエンドポイントへ直接接続する。`ForExec` と状態照会はバックエンド CLI を呼び出し、`ForLog` はログストリーム API を使う。接続 probe の既定間隔は 100ms、exec probe は 250ms である。終了待ちの `ForExit` は毎回の確認がライフサイクル inspect になるため、既定では 100ms から 1 秒の上限までバックオフする。通常のライフサイクル照会を最大 1 秒間隔に制限し、ログストリームの失敗時は直ちに状態を分類する。

**並列起動を妨げない**。コンテナ作成にグローバルロックを置かない（reaper の ID 登録だけ 1 行の書き込みにミューテックスを使う）。Apple Container は既定でホストポートを消費せず、Docker はデーモンが公開ポートを原子的に割り当てる。

**要求された範囲だけスナップショットを制限する**。`Logs` と成功する `LogsWithOptions` 呼び出しは有限の CLI snapshot を完了するが、`Logs` は利用可能な全出力を buffer できる。`LogsOptions{Tail, Since, Timestamps}` は backend 固有で、Docker は 3 つとも受け付けるが、確認した Apple Container CLI の各 version は Tail に `-n` を使い Since と Timestamps を持たない。Apple backend は Tail を `-n` に対応させ、Since と Timestamps を `ErrUnsupportedCapability` で拒否する。`FollowLogsOptions` は stream 経路に同じ Tail、Since、Timestamps を提供し、同じ規則を使う。これらの経路も byte 上限を追加しない。`FollowLogs` は意図的に上限のない stream であり、`io.ReadCloser` を閉じるか context をキャンセルすると CLI process を終了する。wait failure の診断 log 末尾は 1MiB 上限である。

**ストリームを有限に保つ**。
`FollowLogs` は `container logs --follow` の子プロセスを起動して `io.ReadCloser` として返す。
`Close` またはコンテキスト取消では、直接の CLI 子プロセスを終了して回収します。
Unix では停止状態を確認したあと CLI の process group へベストエフォートの `SIGKILL` を送り、続けて直接の子にも kill を送ります。
同じグループに残った helper は終了することがありますが、回収は保証しません。
停止状態を確認できない場合は直接の子（Linux では pidfd）だけを対象にし、古い PGID には signal を送りません。
直接の子を回収した後は、古い数値の process-group ID は使いません。
Windows では保持した process handle で直接の CLI 子だけを終了し、descendant は終了しません。
その他の対応 OS でも直接の子だけを対象とします。
ForLog が診断用に保持するログは 1MiB を上限とする。
`LogsOptions.MaxBytes`、`WithExecMaxBytes`、`ExecTo`、`LogsTo` は byte 上限（先頭 prefix のみ保持）または呼び出し元所有の sink を提供し、bounded capture は `Truncated` と `ErrOutputTruncated` で truncation を通知する。`ForExec` は matcher を指定しない限り `ExecTo` で出力を `io.Discard` へ送り、buffer しない。出力 matcher を指定した場合は最大 64KiB の先頭だけを保持する。

ストリームのエラーは 2 つの段階に分かれる。
`Stream` と公開 API の `FollowLogs` は起動エラーを返す。
ストリームを返した後の CLI 終了エラーは `Read` から返るため、呼び出し側は必ず EOF まで読む必要がある。
`Close` とコンテキスト取消は意図的な終了経路なので、EOF またはコンテキストエラーになることがある。

**操作ごとに期限を決める**。短い inspect query は、呼び出し側や Run の予算が長くても `WithQueryTimeout`（既定30秒）で制限する。Prune は各候補のロック・検証・削除にも query 予算を適用する。転送、スナップショットログ、ライフサイクル変更、削除、検証の再試行は既存の caller deadline を保持し、deadline がない場合だけ query の既定値を使う。public `Exec` は呼び出し側の deadline がない場合に通常30秒の既定を使う。`Run` と明示的な image fetch は pull と create に 10 分の予算を使う。共有 pull のリーダーだけは、個別の呼び出し元のキャンセルから意図的に切り離す。一人の呼び出し元が他の待機者の pull を中止できないようにするためで、各待機者は自分の context がキャンセルされた時点で待機を終了する。`FollowLogs` はライブラリ側の deadline を追加せず、呼び出し元の context をそのまま渡す。`Exec` は呼び出し元に deadline がない場合 30 秒の既定 deadline を適用し、`WithExecTimeout(0)` は意図的な長時間実行 command のための明示的な escape hatch とする。`Exec` のインフラ確認には、期限付きの後続 context を使うことがある。操作全体の既存の caller deadline は保持するが、短い inspect query にはそれより早い上限を適用できる。Client 構築で query timeout を明示しない場合、暗黙 target の検出はベストエフォートのままとし、caller のキャンセルと明示した query 予算の期限切れは構築を失敗させる。timeout の分類は structured context、`Timeout() bool`、signal の証拠だけを使い、arbitrary な workload stderr を timeout として解釈しない。コンテキスト取消時は直接の CLI 子プロセスを kill して回収する。Unix は所有中の CLI process group に残った descendant へベストエフォートの `SIGKILL` を送ることがあるが、回収はせず、停止状態を確認できない場合や回収後は古い数値 PGID に signal を送らない。Windows は保持した process handle で直接の子だけを終了する。子孫の回収は保証しない。

## プロセスの終了コード

`Container.ExitCode(ctx)` は `StateStopped` と backend が報告した終了コードを要求する。
停止していないコンテナでは `ErrContainerNotStopped` を返し、このエラーは `errors.Is` で `ErrExitCodeUnavailable` にも一致する。
`Wait(ctx)` は `StateStopped` まで待ち、終了コードが省略されていれば `ErrExitCodeUnavailable` を返す。
従来 `0, nil` を成功として扱っていた呼び出し側は、これらのエラーを処理する必要がある。

`InspectInfo.ExitCode()` は backend の値を返し、省略時にはゼロを返す。
スナップショットからゼロを正常終了と判定する前に、`State()` と `ExitCodeReported()` を確認する。
同じ snapshot は parse 済み metadata として `Health()`（Docker の healthcheck status と連続失敗回数）、
`ImageDigest()`、`NetworkMode()`、`Networks()`、`NetworkAliases()` を公開する。
Docker の `ImageDigest()` は run 時の参照が digest 固定の場合だけ値を持ち、
Apple は inspect が報告する descriptor digest を返す。Apple は healthcheck、
network mode、network alias を持たないが、接続 network は報告する。

Apple の任意フィールド `status.exitCode` は、取得済みの CLI 1.2.2 と 1.3.0 の fixture には含まれない。
稼働中の Apple service で実際の終了コード報告は未検証であり、フィールドがなければ利用不可のエラーを返す。
Docker の `dead` 状態では報告済みのプロセス終了コードを保持するが、その値は daemon による後処理の成功を保証しない。

## エラー処理

root と backend の error は `errors.Is` と `errors.As` で判別できる。`Classify` は元の CLI エラーと probe エラーを `ErrSystemNotRunning` の error chain に保持する。target に一致する entry がない successful inspect response は `ErrContainerNotFound` を返す。Docker では empty な output も not-found、malformed な output は decode error であり、要求した ID や name に一致しない valid object は parser が拒否する。built-in wait strategy は timeout / cancellation 経路で context error を保持する。

- `ErrSystemNotRunning`：CLI 呼び出しが失敗した後、バックエンド固有の liveness probe が Apple Container のシステムサービスまたは Docker daemon の停止を判定した場合に返す。元の CLI エラーと probe エラーは error chain に保持し、permission、configuration、caller cancellation はこの sentinel に分類しない。Docker の失敗自体がデーモンの応答や確定的な not-found（例: `Error response from daemon: No such container: ...`）であれば daemon が応答した証拠なので probe を省く。ただし `Error response from daemon:` の後が Docker の daemon 停止診断（`Docker Desktop is unable to start` や `connection refused` など）に一致する場合は応答済みとして扱わない。probe の結果は target ごとに 1 秒キャッシュし、待機ループで失敗が続いても失敗ごとに probe を起動しない。
- `ErrContainerNotFound`：backend が missing container を示す CLI failure を分類した場合、または inspect response に要求した ID / name に一致する entry がない場合。malformed な inspect output は decode error であり、この sentinel にはならない。
- `ErrImageNotFound`：Docker の `PullNever` precheck がローカルイメージを見つけなかった場合。
- `ErrPullNeverUnsupported`：backend（Apple Container）が暗黙の fetch なしに `PullNever` を守れない場合。`Run` と `Pull` は CLI 呼び出し前に拒否する。`PullMissing` または `PullAlways` を使う。
- `ErrImageIdentityUnavailable`：成功した image inspect が repository-bearing digest または検証済み local image ID を返さず、mutable tag fallback も指定されていない
- `ErrImageIdentityNotLocal`：選択した policy で pinned reference が local image store に存在しないことが確認された。Apple の `container run` に暗黙の fetch を許さない
- `ErrImageIdentityMismatch`：inspect が別 image の identity を返した。mutable tag fallback は使わない
- `ErrOutputDelivery`：caller-owned output sink が CLI output を拒否した場合。元の writer error は chain に残る
- `ErrReuseMismatch`：再利用時の設定、image、platform、network、port、reuse group の不一致。Docker の一時的な port binding の未反映は再試行し、attach 予算の終了時は `context.DeadlineExceeded` にも一致する。Apple の明示的な publication の欠落は即座に不一致とする。呼び出し元の取消や所有権・世代の検証失敗は構成不一致に分類しない。
- `ErrPortNotExposed`：ポートが宣言も公開もされておらず、または宣言済みポートに利用できる host binding がなかった場合。
- `ErrGenerationReplaced`：delete 時の generation check が同じ名前の置き換えを検出した場合。reuse は handle を返す前のウィンドウ付き検証で観測した置き換えを拒否する。検証は wait 後に新鮮な同一性検証済み観測がなければ再 inspect し、wait なしでは ensure の観測が新鮮かつ `WithFiles` コピーがない場合だけ再利用する。
- `*CLIError`：バックエンド CLI が 0 以外で終了した場合。バイナリ、引数、終了コード、分類用の有界な末尾 stderr ウィンドウを保持する（描画時の診断は秘匿化され 64KiB 上限）。root の `CLIError` alias は `CHANGELOG.md` の `0.3.0` 節に記載され、`v0.2.0` にはない。
- `ErrContainerNotFound` と `ErrGenerationReplaced` も同節に記載されている。
- `ErrCopyFileNotRegular`：Docker の copy-out archive entry が regular file でない、または staging した copy が開く前に置き換えられた
- `ErrCopyFileFromContainerUnsupported`：選択した backend または host が型安全な copy-out を実装していない(Apple Container、Docker client/server が 29.7.0 未満、必要な open flag がない host、または Windows Go 1.23 から 1.25)
- `ErrInvalidConfig` / `*ConfigError`：作成前に拒否した backend 非互換の option 組み合わせ
- `ErrEndpointUnreachable`：リモートデーモンの loopback など、client から到達できない binding
- `*ExecTerminationError` / `ErrExecTerminationUnsupported`：context の期限切れまたは取消によって local CLI が終了した場合。backend 側 exec process は残っている可能性がある

backend の `run` が成功した後に非 reuse `Run` が失敗した場合、作成後の rollback error を返す。rollback 削除にも失敗すると、コンテナが残ったことを message に含める。backend の `run` 自体の失敗は別の best-effort `cleanupFailedCreate` 経路を使い、その cleanup error は元の classified error に連結しない。reaper の登録・削除 error も返さない。Reuse は wait error を返し、共有コンテナは残す。

ライブラリ自身が `container system start` を実行することはない。このコマンドはカーネルインストールで対話プロンプトを出しうるため、テストライブラリが暗黙に実行してよい操作ではない。

## パッケージ構成

以下は中核となる構成であり、ファイル一覧ではない。
ルートパッケージは公開 API とバックエンド中立のライフサイクルコードを持つ。
バックエンド実装は argv の組み立てと inspect の正規化を担う。共有ライフサイクルコードは
具象バックエンド型のアサーションやバックエンド名の比較ではなく、
`engine.capabilities()`、`engine.target()` が返す任意の `engineTarget`、および engine の
image identity / network compatibility メソッドを通じてバックエンドのポリシーを問い合わせる。

```
container-go/
├── run.go            // Container 型、Run、rollback、状態アクセサ
├── lifecycle.go      // ライフサイクル・待機・exit code・attach stream のメソッド
├── inspect.go        // State、inspect キャッシュ、identity 検証
├── endpoint.go       // Host、Port、Endpoint
├── options.go        // config 検証、timeout、runner、Docker target の配線
├── options_reuse.go  // WithReuse・reuse group・name・env・command・label・platform の option
├── options_resources.go // CPU・memory・特権・init・DNS・signal・capability・ulimit・user・working directory
├── options_network.go   // port・network・alias・hostname・extra host
├── options_mounts.go    // bind・volume・tmpfs mount
├── network.go         // Network handle、Client.NewNetwork、Network.Remove、network reaper 登録
├── network_prune.go   // Prune が実行する managed network sweep
├── wait_adapter.go   // Container から wait.Target への適合
├── pull.go           // pull policy とプロセス内 pull 集約
├── reuse.go          // ensure/attach フローと reuse のエラー値
├── reuse_create.go   // 解決済み create パス、copy、待機、inspect リトライ
├── reuse_compat.go   // 所有権・image・config・port の互換性
├── reuse_rollback.go // 削除と rollback
├── reuse_prune.go    // PruneReuseGroup
├── cleanup.go        // Cleanup、TerminateContainer、Prune
├── reaper.go         // watchdog reaper の登録、spawn、replay
├── reaper_native.go  // self-exec する watchdog loop と delete gate
├── exec.go           // Exec、ExecTo、ExecOption
├── logs.go           // Logs、LogsWithOptions、LogsTo、FollowLogs
├── output.go         // bounded reader、sink、truncation error
├── copy_validate.go  // copy 前検証とパス正規化
├── copy_stage.go     // アーカイブの staging と展開
├── copy_exec.go      // copy 実行制御
├── env.go            // env ファイルの調整
├── env_unix*.go      // Unix env ファイルの作成・cleanup・GC・root lock・検証
├── env_windows.go    // Windows env ファイルのライフサイクル
├── errors.go         // 公開エラー値
├── backend.go        // バックエンド選択
├── engine.go         // バックエンド interface、target scope と正規化情報
├── engine_capabilities.go // バックエンド capability と target-scope の共有ヘルパ
├── engine_apple.go   // Apple Container の engine 型・config 検証・platform ヘルパ
├── engine_docker.go  // Docker の engine 型・config 検証・default host・network ヘルパ
├── engine_docker_network.go // Docker の network argv・inspect パース・absent/in-use 判定
├── engine_*_args.go     // backend の argv ビルダー
├── engine_*_parse.go    // inspect・image・list・reuse group の JSON パース
├── engine_*_errors.go   // backend の stderr 分類
├── engine_*_runtime.go  // probe と version metadata
├── engine_docker_resolve.go // Docker のエンドポイントとコンテキスト解決
├── engine_*_target.go   // backend の target scope と診断ポリシー
├── engine_*_identity.go // backend の image identity と network 互換ポリシー
├── namelock.go       // 協調プロセス用の名前 lock
├── flight.go         // プロセス内 single-flight helper
├── internal/cli/     // CLI runner、streaming、エラー分類
├── internal/inspect/ // inspect JSON モデルとデコード
└── wait/             // 公開待機戦略
```

`internal/cli` の runner はインターフェースであり、テストではフェイク実装を注入する。
`internal` パッケージは外部 API ではないため、利用者は root と `wait` の公開パッケージに依存する。
root パッケージは公開 alias として `Runner`、`WriterRunner`、`StdinRunner`、
`RunnerOutputStats` を export する。

runner の契約は次のとおりです。

```text
type Runner interface {
    Run(ctx context.Context, args ...string) (stdout []byte, stderr []byte, err error)
}

type WriterRunner interface {
    Runner
    RunTo(ctx context.Context, stdout, stderr io.Writer, args ...string) (RunnerOutputStats, error)
}

type StdinRunner interface {
    Runner
    RunWithStdin(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (RunnerOutputStats, error)
}

type RunnerOutputStats struct {
    StdoutBytes     int64
    StderrBytes     int64
    StdoutTruncated bool
    StderrTruncated bool
}

func (s RunnerOutputStats) Truncated() bool
```

`Runner` だけを実装する runner も有効であり、`ExecTo` と `LogsTo` は
`Run` の戻り値をバッファする fallback を使い、`WithExecStdin` は
`ErrUnsupportedCapability` を返します。`FollowLogs` とその他の follow-log
method は `Streamer` を要求し、実装しない場合は失敗します。
`CopyFileFromContainer` は runner が `WriterRunner` を実装しない場合に
`ErrCopyFileFromContainerUnsupported` で fail closed します。カスタム runner は
`WriterRunner` と `StdinRunner` を直接実装するか、`ExecRunner` を embed して
すべての任意 capability を継承できます。

## テスト戦略

**ユニットテスト**では、固定 JSON を返すフェイク `Runner` を注入し、実機なしで argv 組み立て、JSON デコード、エラー分類、wait strategy のロジックを検証する。本番 code が非 nil を前提とする依存には、テストでもフェイク実装を渡す。integration tag のない `examples/compile_test.go` は、README の英語版・日本語版と design document の両方から fence された code block をすべて抽出し、対応する block をコメント除去後に比較する。`go` block は parse して一時 module 内で compile し、一時 module は現在の checkout への引用符付きローカル `replace` を使う。`text` のシグネシャ一覧は実行対象ではない。

**統合テスト**は `integration` build tag を使う。root のテストスイートには Apple Container と Docker のライフサイクル、接続、exec、copy、cleanup、Reuse、watchdog のケースがある。各バックエンドの helper は先に CLI とサービスを確認し、利用できなければ skip する。`make integration` は両バックエンドを実行して pull が重い bench と singleflight を除外し、`make integration-docker` は Docker を選択する。`make bench-integration` は pull が重いシナリオと独立したベンチマークモジュールを実行する（nested `bench/` module は Go 1.26+）。

**CI**：`.github/workflows/ci.yml` は `ubuntu-latest` で Go 1.26.0 と安定版 Go を使い、ユニットテスト、race テスト、lint、`govulncheck`、Docker 統合テストを実行する。
cross-platform job は `windows-latest` と `macos-latest` でもユニットテストと integration tag 付き vet を実行する。
cross-build job は `ubuntu-latest` で `solaris/amd64`、`illumos/amd64`、`aix/ppc64` を build と vet し、テストは実行しない。
AIX (`aix/ppc64`) は build-only で、テストは実行せず実行時サポートも主張しない。
AIX には `flock(2)` がないため、process 単位の非ブロッキング `fcntl` record lock を
使う（同じ process の 2 つの descriptor が両方 lock でき、どちらかの close/unlock で
process 全体の lock が解放される）。reaper の teardown は直接の子だけを終了する
fallback になる。
Apple Container 統合テストは必要なサービスとホスト環境がないためローカルで実行する。
Windows の Docker copy-out は Go 1.26 以上と Docker client/server 29.7.0 以上を使って手動で統合テストする。
ローカルでは `CONTAINERGO_BACKEND=apple` または `CONTAINERGO_BACKEND=docker` でバックエンドを 1 つだけ実行できる。

## バックエンド（v0.2 と現在の開発版）

v0.1 は Apple Container 専用だった。
v0.2 で Docker バックエンドを追加し、Linux と Windows でも同じ API を使う。

**選択**：`CONTAINERGO_BACKEND` 環境変数を最優先し、`apple` または `docker` を受け付ける。未指定なら OS で決め、macOS は Apple Container、Linux と Windows は Docker になる。macOS で Docker Desktop を使う場合は `CONTAINERGO_BACKEND=docker` を設定する。

**方式**：Docker も `os/exec` の CLI ラッパーにする。container-rs は Docker Engine API を直接呼ぶが、本ライブラリは直接 API を使わない。直接 API クライアントは tar の生成、ログストリームの逆多重化、レジストリ認証、Windows の名前付きパイプを自前実装することになるため、CLI ラッパーを使う方が既存の runner 層（argv 実行、timeout、streaming）を共有できる。`DOCKER_HOST`、Docker context、認証の解決は docker CLI に委ねる。`DOCKER_HOST` および Docker context の remote daemon を検出し、remote endpoint として解決する。

**内部構造**：バックエンドは「引数の組み立て」と「inspect 出力の正規化」だけを担う内部インターフェースにする。プロセス実行(ランナー)、待機戦略、クリーンアップ、検証は両バックエンドで共有する。正規化した情報には、ライフサイクル状態(created、running、restarting、stopping、stopped、paused、unknown)、ラベル、image 参照、利用できる場合の backend ID、コンテナ IP、Docker network mode、公開ポートの束縛（コンテナポート → ホストアドレスとポート）を含める。backend ID が stable identity で、IP と binding は動的であり、endpoint 読み取りでは短い dynamic-inspect TTL の間だけ再利用する。

**Image 処理**：両バックエンドとも、明示的な image inspect と pull コマンドで pull policy を実装する。Docker の run argv は `--pull=never` を追加し、Apple Container も同じ明示的な policy 経路を使う。並行 pull は同一プロセス内で、backend、image、platform、操作が同じ場合だけ集約する。

**Apple capability の違い**：`appleEngine.checkConfig` は、CLI 呼び出し前に non-Linux または不正な Apple platform(bare `linux` と invalid variant を含む)、Apple 規格外の container/network name、200 MiB 未満の memory、publish port 1、publish の overlap、64 個を超える publish descriptor を拒否する。`WithPrivileged`、`WithExtraHost`、`WithHostname`、`WithStopSignal` は `ErrUnsupportedCapability` で拒否し、Apple の `--cpus` が整数のみを受け付けるため小数の `WithCPUs` も同じ error で拒否する。`WithShmSize`、`WithCapAdd`、`WithCapDrop`、`WithUlimit`、`WithReadOnlyRootFS`、`WithInit`、`WithDNS`、整数の CPU 値は Apple の `--shm-size`、`--cap-add`、`--cap-drop`、`--ulimit`、`--read-only`、`--init`、`--dns`、`--cpus` にそのまま渡す。`WithExposedPorts` は library 側の宣言で、Apple の `--publish` flag には変換しない。Apple には run 時の no-fetch スイッチがないため `PullNever` も拒否し、`ErrPullNeverUnsupported` と明示的な fallback(`PullMissing`/`PullAlways`)を契約とする。公開 `Pull` にも同じ platform/capability 検証を適用する。memory の文法違反と overflow は option の検証で `checkConfig` より前に拒否する。

**接続エンドポイントの違い**：Docker Desktop(macOS / Windows)ではコンテナ IP にホストから到達できないため、Docker バックエンドは testcontainers と同じ公開ポートモデルを既定とする。
`WithExposedPorts` で宣言したポートは自動的にランダムポートへ公開する(ローカルは `-p 127.0.0.1::<port>`、リモートデーモンでは `-p 0.0.0.0::<port>`)。
リモートとは、このマシンを指さないあらゆる `DOCKER_HOST` のことであり、`tcp://host`、`ssh://user@host`、スキームなしの `host:port` / ホスト名が該当する。
一方 `unix://`、`npipe://`、ループバックアドレス、空値はローカルのままである。
Docker CLI が受け付けるクライアントプロトコルは `unix`、`tcp`、`npipe`、`ssh` であり、それ以外のスキームは利用可能な `DOCKER_HOST` ではない。
`Host` は `127.0.0.1`(リモート時はそのホスト名)、`MappedPort` は割り当てられたホストポートを返す。
unspecified 束縛は loopback へ解決しながら IPv4 と IPv6 のファミリーを維持し、明示的な IPv6 アドレスは `netip` で正規化する。
リモートデーモンで明示または再利用された loopback 束縛は拒否する。
その待ち受け先はリモートマシンの loopback であり、client 側の書き換えでは到達できないためである。
`ssh://` のホスト名は直接 dial 可能でなければならず、ProxyJump や踏み台越しのエイリアスは手動の `ssh -L` 転送が必要である(CLI の SSH セッションが運ぶのは Docker API だけであるため)。
`DOCKER_HOST` と Docker context（アクティブまたは明示設定）の双方が remote daemon として解決される。
ランダム割り当てはデーモンが起動時に原子的に行うため、Apple Container で避けた「空きポート確保の競合」は発生しない。
Apple Container バックエンドの既定(直接 IP)は変えない。

**クリーンアップの違い**: watchdog リーパーは削除サブコマンドをバックエンドごとに切り替え(Apple は `delete --force`、Docker は `rm --force`)、対応するすべてのプラットフォームで同じ Go ループを動かす。
self-exec できない build (`c-shared`、`c-archive`、setuid/setgid、build info がこの module を含まない host) にはリーパーがなく、異常終了時の回収は通常経路(`Cleanup`、ロールバック)と `Prune` に依存する。
`Prune` は Docker ではデーモンのフィルタ(`--filter label=... --filter status=exited --filter status=dead --filter status=created`)を使える。`dead` はデーモンが回収できない停止済みコンテナで、`exited` だけだと取りこぼす。`created` は作成途中で放置された起動を回収する。出力は `--no-trunc --format {{.ID}}` の full container ID である。

**liveness detection**：probe command は backend ごとに切り替える（Apple は `system status`、Docker は `version --format {{.Server.Version}}`）。

## スコープ外

- `container build` / `docker build` による Dockerfile ビルド。
- Apple Container でのネットワーク作成と管理。Docker では `Client.NewNetwork` と `Network.Remove` で user-defined network を作成・削除できる。Apple backend は CLI 呼び出し前に `ErrUnsupportedCapability` を返し、`WithNetwork` はどちらの backend でも既存の名前付きネットワークへ接続できる。
- ボリュームの作成とライフサイクル管理。`WithMounts` は bind、名前付きボリューム、tmpfs を使えるが、ライフサイクルは呼び出し元が管理する。remote Docker daemon への bind mount は `ErrUnsupportedCapability` で拒否し、ローカル Docker daemon では Windows の host path も受け付ける。
- testcontainers のモジュール群（postgres など）に相当する高水準パッケージ（コア安定後に検討）。
- Docker Engine API の直接クライアント。現在の transport は CLI ラッパーであり、直接クライアントは隠れた fallback ではなく将来的な決定事項である。

## 未解決の製品上の決定

現在の API が暗黙に意味を与えない事項を、ここに明記する。

- **Apple の名前ベース削除**：non-empty で一致する作成世代チェックと per-name `flock` は、同じ host で本ライブラリの generation-checked `Terminate` / failed-create cleanup、`Prune` / `PruneReuseGroup`、および名前で address する reaper entry を保護する。同じ窓で外部の CLI が delete して再作成した場合には区別できず、外部競合を閉じるには backend の不変 ID または原子的な条件付き削除が必要である。
- **remote Docker の検出**：remote endpoint は `DOCKER_HOST` および Docker context（`tcp://` および `ssh://` トランスポートをサポート）の両方から解決される。
- **Reuse の互換性**：両 backend で image を検査する。Docker は published port binding も検査するが、Apple は inspect data に `WithExposedPorts` の宣言を残さないため比較できない。`WithMemory`、user、working directory、entrypoint、cmd、mounts、custom labels、read-only root filesystem、init、DNS server のリスト、stop signal は作成時の fingerprint と比較する。`WithReuseEnvFingerprint` を指定しない限り、`env` の差は attach 時に無視する。分離が必要なら別の名前を使う。
- **logger injection**：汎用 logger hook は存在しない。テスト専用の `WithTestLogger` は `t.Logf` のみを sink とし、ログ content は既存の `Logs`/`FollowLogs` と同じ範囲で、`t.Logf` へ出力する前に設定値と構造的 secret を redact する。
- **remote bind mount**：remote Docker daemon への bind mount は、daemon が source path を自分の host で解決するため拒否している。remote bind mount をサポートするかは未解決である。ローカル Docker daemon では Windows の host path を受け付ける。
- **UDP readiness**：`ForListeningPort` と `ForExposedPort` は TCP-only で、UDP 宣言は endpoint 設定にだけ使う。UDP probe を追加するかは未解決である。
- **Stop timeout の精度**：公開 option は duration を受け付けるが、両 backend は whole seconds を取るため正の sub-second 値は切り上げ、backend limit を強制する。sub-second 精度を保持するかは未解決である。
- **reaper 登録**：登録は best-effort である。登録 error は無視され、通常の cleanup が fallback として残る。
- **Docker Engine API の直接化**：現在のベンチマークの決定は延期する。CLI latency や別の要件が合意した閾値を超えた場合にだけ再検討する。

## 実装フェーズ（歴史）

以下は元の実装順序を記録したものである。
設計の歴史として保持するものであり、現在の API やロードマップの契約ではない。

1. プロジェクト基盤：go.mod、CI、Makefile
2. CLI runner 層：`internal/cli`、timeout、エラー分類、`ErrSystemNotRunning` 判定
3. inspect JSON モデル：`internal/inspect`
4. Core API：`Run`、options、`Container` の lifecycle（start、Stop、Terminate、rollback）
5. 接続情報 API：`Host`、`MappedPort`、`Endpoint`、`ContainerIP`、`WithPublishedPort`
6. 待機戦略：`wait` パッケージ一式
7. Exec、Logs、Copy
8. Cleanup：`Cleanup`、`Prune`、session labels、watchdog reaper
9. Security 仕上げ：env-file 経由の環境変数、入力検証の網羅、log masking
10. 統合テストと手順化
11. ドキュメントとサンプル：README、使用例

v0.2（Docker backend）は次の順で進めた。

12. Backend abstraction：argv 組み立てと inspect 正規化の interface、Apple 実装の切り出し
13. Docker engine：run / inspect / lifecycle / exec / logs / copy の argv と JSON 解析
14. Docker の接続情報：ランダム公開ポート、`Host` / `MappedPort`、`DOCKER_HOST`
15. Backend 選択と周辺：`CONTAINERGO_BACKEND`、OS 既定、reaper / Prune / probe の切替
16. Docker 統合テストとドキュメント更新

## 参考資料

- [apple/container](https://github.com/apple/container) v1.2.2 / v1.3.0 の command・source リファレンスおよび `ContainerResource` ソース
- [shiguredo/container-rs](https://github.com/shiguredo/container-rs)：XPC 直結方式の先行実装。watchdog リーパー、クリーンアップ契約、macOS 固有の制約(ポート競合、転送切断)の整理を参考にした
- [testcontainers-go](https://github.com/testcontainers/testcontainers-go) v0.44.0：API 形状(functional options、wait 戦略、nil 安全なクリーンアップ)の参照元
