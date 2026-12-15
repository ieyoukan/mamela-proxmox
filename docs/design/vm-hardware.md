# VM のハードウェア（PCI パススルーなど）を宣言する（設計）

- 状態: 段 1・段 2 を実装（2026-12-15、Pome 0.4.0）。段 3 以降は提案のまま。実装で変えたところは「[実装（段 1・段 2）](#実装段-1段-2)」
- 対象: mamela-proxmox（`ProxmoxExistingVM`、`ProxmoxVM`、catalog、権限の表、guard）、Proxmox Pome。使う側は home-infra-mamela の `prod/k3s`
- 関連: Mamela の ADR 0006（Proxmox は核の外）、0008（catalog）、0013（宣言から消したもの）、0016（linux の部品）、0019（既存の k3s）、0022（`nodes.Nodes`）。アプリ側は 3d-scanner の `docs/gpu-worker.md`

## 実装（段 1・段 2）

段 1 と段 2 は、次のとおり実装した。下の「決定（案）」と違うところは、ここが正しい。

- **表（`proxmox/vmconfig.go`）:** 列は key（族は接頭辞と数）、Spec のフィールド、いつ効くか、`VM.*` の権限と理由、マッピングの種類（`pci`）、外せるか（`Removable`）、値（catalog の `values`）。行は `cores`・`memory`・`onboot`（段 1）と、`machine`・`hostpci`（段 2）。
  - 表から作るもの: `configure-vm` のフォーム、catalog の値（`ConfigValues`）、`ConfigParams`、`configure-vm` の needs（宣言したフィールドのぶんだけ使う）、guard の `existingVMParams` と `delete` の検査。
  - 段 1 の前後で、マニフェスト（版を除く JSON）・`pome/catalogs/proxmox.json`・`kinds.emel` は同じだった（段 1 のコミット）。
  - 使うのは `ProxmoxExistingVM` だけ。`ProxmoxVM`（作る VM）と `POST /nodes/{node}/qemu` には、まだ入れていない（次）。
- **`hostpci` は hostpci0〜3 の 4 つまで。** 宣言の並びが hostpci0 から順に入り、並びにない hostpci0〜3 は `delete` で外す。`delete` の catalog の値は hostpci0〜3 の組み合わせ（15 通り）だけ。hostpci4 以降を持つ VM、アドレス指定（`host=`）か ROM ファイルのデバイスを変える・外す差分は `change-vm-device-by-address`（しない）にする（「決めていないこと」の、人が足した番号の扱い）。
- **宣言の形:** Pome の `Hostpci(mapping: String, pcie: Bool, rombar: Bool, x_vga: Bool)`（`PciMapping` は段 3 で）、`hostpci_of(mapping)`（計算用の GPU: pcie、ROM あり、画面にしない）、`ExistingVm` の `machine: Option[Machine]` と `hostpci: Option[List[Hostpci]]`。
  - `Machine` の値は `Q35Chipset`・`I440fxChipset`。Emela は `Q35` を型の名前（ヴァリアント）と認めない（大文字と数字だけの名前）ので、Spec の `machine` には `values` タグを付けず（Mamela の生成器が `Q35` を作って `emela fmt` が落ちる）、Pome の enum で名付けて、文字列 `"q35"`・`"i440fx"` にする。
  - Spec の `hostpci` は `{"devices": [...]}` の入れ子にした（Kinds では `Option[HostpciList]`）。Mamela の生成器は、省略できるリストの空を「書かない」にするので、`Some([])`（すべて外す）を書けないため。
  - 書く値: `machine` は `pc`・`q35`（版を固定しない）。比較は型で（`pc-q35-9.2+pve1`、`type=q35,...` も q35）。`hostpciN` は `mapping=<id>[,pcie=1][,rombar=0][,x-vga=1]`（既定と違うものだけ、決まった順）。
- **pending:** `GET /nodes/{node}/qemu/{vmid}/pending` を既存の VM の観測で読み、表のキーのうち保留のものを状態の `pending` に入れる。`GET .../config` は保留を当てた値を返すので、plan は保留のあいだも in sync になる。待ちは、差分でなく健全性（Mamela の ADR 0020）の `degraded`（PVE-0601）で示す（ホストが健全性を求めたときだけ）。`reboot-vm` の理由に、効く保留のキーを書く。
- **guard（PVE-0501〜0507）:** 3 章の表のとおり。決めたこと:
  - `[[provider.proxmox.guard.mappings]]`（`id`）は段 2 に入れた。bootstrap は名指しした id の `/mapping/pci/<id>` にだけ `Mapping.Use` を付け（ロール `MamelaLabMapping`、手順 5a）、guard の PVE-0101・0102 がちょうどであることを確かめる。名指しがなければ、マッピングの ACL は付けない。
  - 付け替える・外すデバイスも、そのマッピングが名指ししたものでなければ止める（Proxmox は古い値の `Mapping.Use` も確かめる: `check_hostpci_perm`）。
  - 装置は bus:slot（function を除く）で同じとみなす。IOMMU グループの検査は、同じ slot のほかの function を除く。`hardware/pci` は既定のまま読む（ブリッジ・メモリコントローラー・プロセッサーは Proxmox が一覧に出さないので数えない）。
  - 使用中は、同じノードのほかのゲストを、止まっているものも数える（同じマッピング、またはマッピングかアドレスが同じ slot を指すもの）。
  - メモリは、動いている VM がデバイスを持つか渡されるとき、`memory`（変えるなら新しい値）から今使っているぶん（`/cluster/resources` の `mem`）を引いた残りを数える。
  - 読むのは、設定がマッピングを名指ししているときだけ（`GET /cluster/mapping/pci`、名指ししたマッピングの項目があるノードの `GET /nodes/{node}/hardware/pci`）。
- **権限（PVE の `Qemu.pm` の `check_hostpci_perm`・`$hwtypeoptions` で確かめた）:** `machine` は `VM.Config.HWType`。`hostpciN` と、hostpciN の `delete` は `VM.Config.HWType` と `/mapping/pci/<id>` の `Mapping.Use`。`GET .../pending` は `VM.Audit`。guard が読む 2 つは監査用 Token（`PVEAuditor`）で読む。

## 文脈

2026-12 に、GTX 1060 を本番の k3s-worker-1（VM 211、monaka）へ手でパススルーした。必要だったものを層に分けると、次のとおり。

| 層 | 中身 | 今、宣言できるか |
|---|---|---|
| Proxmox ホスト | IOMMU（カーネルの引数）、vfio のモジュール、nouveau を止める | できない。API がなく、`NodeFile` はカーネルとブートのものを書かない（ADR 0016 §2） |
| クラスタの PCI マッピング | `/cluster/mapping/pci`（どのノードのどの装置を何と呼ぶか） | できない |
| VM の設定 | `hostpci0`、`machine: q35` など | **できない。** `ProxmoxExistingVM` が持つのは `cores`・`memoryMib`・`diskGib`・`onboot`・`power` だけ。送る form も `cores, memory, onboot, tags, digest` に限っている |
| VM の中 | NVIDIA のドライバー（580 系列）、nvidia-container-toolkit | 部品（`NodeAptRepo`・`NodePackage`）はある。ただし `prod/k3s` は w1 に k3s の 2 種類しか開いておらず、4 台は Control Plane の `observe_only` |
| k8s | device plugin、RuntimeClass | home-manifests（Argo CD）で宣言済み |

home-infra-mamela は、Mamela を「汎用の IaC」として家で使う実例である。VM のハードウェアは、GPU のあとも USB の機器、CPU の型、ballooning など、増え続ける。1 つずつ場当たりで項目を足すと、項目ごとに権限・guard・反映の仕方がばらばらになる。

## 目標

1. GPU のパススルーを、宣言・plan・承認・apply の流れで扱う（VM の設定と PCI マッピング）。
2. VM の設定項目を **同じ型の手順で** 足せるようにする。項目ごとに「値の形、いつ効くか、要る権限、guard、外し方」を決めた表を持ち、そこから catalog・権限の検査・Emela の型が揃って出る。
3. 今の約束を崩さない:
   - 宣言した値だけを観測・比較・変更する。
   - 既存の VM は人が頼まない限り再起動しない。
   - 送るすべての呼び出しと引数は catalog で審査済み。
   - token は要る権限ちょうどしか持たない。

## 範囲の外（この設計でもしない）

- **ホストのカーネルの引数・モジュール・initramfs。** API がなく、書けば Proxmox ホストの再起動が要る（そのホストの k3s server と LXC も道連れ）。Mamela は **観測して前提として確かめる**だけにし、設定は手順書（home-infra-mamela の `docs/`）に残す（5 章）。
- **生の逃げ道。** 任意の `args`（QEMU の引数）、`hookscript`（ホストで root として動く）、マッピングを経ない生の `hostpci`（Proxmox は root にしか許さない）。どれも catalog と権限の保証を外れる。
- **ディスクとネットワーク。** proxmox-csi のディスクは今までどおり触らない。

## 決定（案）

### 1. VM の設定項目の表（`proxmox/vmconfig.go`）

項目ごとに 1 行の、審査済みのデータにする。catalog の `Reviewed` と同じ考え方である。

| 列 | 意味 | 例（`hostpci`） |
|---|---|---|
| key | Proxmox の設定のキー（番号つきは族） | `hostpci0`〜`hostpci15` |
| 宣言の形 | Spec のフィールドと型。`doc` タグから Pome の `kinds.emel` が生成される | `hostpci: [Hostpci]` |
| 正規形 | Proxmox の property string を読み書きする形。比較は正規形で（既定値の省略、キーの順） | `mapping=gtx1060,pcie=1` |
| いつ効くか | `now`（即時）、`next-start`（次の起動まで pending）、`stopped`（止めないと変えられない） | `next-start` |
| 権限 | 権限の表（`permissions.go`）の `ConfigParams` に入る行 | `VM.Config.HWType` on `/vms/<vmid>`、`Mapping.Use` on `/mapping/pci/<id>` |
| guard | apply の前に確かめること | 3 章 |
| 外し方 | 宣言から消す（＝管理をやめる、残す）と、`absent`（＝消す）の区別 | `Some([])` で `delete=hostpci0,…` |

決まりは 4 つ。

- **表にない項目は、送ることも読むこともない。** 項目を足すのは、表に 1 行足して審査すること。
- **生成と検査で揃える。** catalog の生成（`catalogs/generate.go`）が、表の項目を `PUT /nodes/{node}/qemu/{vmid}/config` と `POST /nodes/{node}/qemu` の form に入れる。そのうえで、Proxmox の API スキーマ（`pve-api.lock` の apidoc）にその引数があることと、権限の表がスキーマの言う権限を覆っていることを確かめる。
  - guard が持つ「既存の VM に送ってよい引数」の一覧（`guard.go` の `existingVMParams`）も、手で書かずに表から作る。provider と guard の一覧がずれない。
  - テストは「表のすべての項目に、権限と guard と外し方がある」ことを確かめる。
- **`ProxmoxVM` と `ProxmoxExistingVM` は同じ表を使う。** 作る VM は作るときの form に入れ、既存の VM は `configure-vm` で送る。LXC は族が違う（`devN` など）ので、同じ形の別の表にする（6 章）。
- **値の集合の項目（`hostpciN`・`usbN`）は、族ごとに所有する。** `Some(...)` と宣言したら、その族の番号すべてを観測・比較し、並びのとおりに `0` から詰める。`None` なら読まない。

`delete` は今の `setExistingVMConfig` が送らない引数である。足すときは catalog の `values` で、表の「外し方」を持つ項目（`hostpciN`、`usbN` など）だけに限る。scsi1 以降（CSI のディスク）を消す値は、catalog が通さない。

### 2. pending を観測し、再起動は今までどおり人が頼む

- 読む呼び出しに `GET /nodes/{node}/qemu/{vmid}/pending` を足す（`VM.Audit`）。状態に `pending`（表の項目のうち、次の起動を待っているもの）を持つ。
- `next-start` の項目を変えた plan は、その変更と「次の起動で効く」ことを示す。既存の VM では、そのあと in sync と言わず、`pending` を理由に待ちを示す。
  - 再起動は明示の `reboot-vm`（`mamela act --confirm`）で行う。Proxmox の reboot は pending を適用する。
- K3s の Pome は、もう「マシンの再起動の順番（agent が先、全員 Ready、etcd が健全）」を持っている（`mamela.caps` の `order machine restarts`）。w1 の `reboot-vm` はその順番に従う。
  - drain は Kubernetes の層の仕事で、今までどおり範囲の外（`k3s-operations.md`）。
- `ProxmoxVM`（Mamela が作った VM）は、今 `cpu`・`memory_mib` を変えると承認付きで再起動する（`resize-vm`）。表の `next-start` の項目もそれに乗せる。

### 3. PCI パススルー

**マッピングだけを使う。** `hostpci` は、クラスタの PCI マッピングの id を指す形（`mapping=<id>`）だけを宣言できる。

- 生の装置（`host=0000:01:00`）は Proxmox が root にしか許さない。Mamela の token は root ではない。
- マッピングなら、権限がマッピングごとの ACL（`/mapping/pci/<id>` の `Mapping.Use`）で絞れる。最小の権限という今の約束に合う。

**宣言の形（Pome）:**

```emel
pub type Hostpci(mapping: PciMapping, pcie: Bool, rombar: Bool, x_vga: Bool)
pub type ExistingVm(…, machine: Option[Machine], hostpci: Option[List[Hostpci]])
```

`PciMapping` は、段 1 では名前で既存のマッピングを指す。段 3 では宣言して作る（4 章）。

**guard（apply の前。監査の token で、クラスタ全体を見て）:**

| 確かめること | どう見るか |
|---|---|
| マッピングがあり、VM のノードの項目がある | `GET /cluster/mapping/pci` |
| その装置がノードにあり、ID（vendor:device、subsystem）がマッピングと合う | `GET /nodes/{node}/hardware/pci` |
| IOMMU が効いている | 同じ呼び出しの `iommugroup`（-1 なら効いていない）。ホストの前提（5 章）が満たされていなければ、理由と手順書を示して Blocked |
| IOMMU グループに、ほかの装置がない | 同じグループの、同じ装置のほかの function（GPU の音声 `.1` など）以外があれば Blocked。グループごと渡すことになるため |
| ほかのゲストが同じマッピングや装置を使っていない | guard の token はクラスタ全体のゲストを見ている。境界の外のゲストの設定も、記録のために読んでいる |
| `pcie=1` なら `machine` が q35 | 宣言か観測の値 |
| メモリ | パススルーする VM はメモリをすべて固定で確保する（ballooning が効かない）。guard の空きメモリの計算では、その VM の `balloon` でなく `memory` の全部を数える |

**権限の表に足す行（PVE 9.2 のハンドラーで確かめる）:**

- `hostpciN`: `VM.Config.HWType` を `/vms/<vmid>` に、`Mapping.Use` を `/mapping/pci/<id>` に。
- `machine`: `VM.Config.HWType`。
- 読むもの: `Mapping.Audit`（マッピング）と、ノードの PCI の一覧に要る権限。guard の監査の token に足す。

マッピングは pool の外（クラスタの資源）にある。境界の設定（`[provider.proxmox.guard]`）に、使ってよいマッピングを名指しする `[[provider.proxmox.guard.mappings]]` を足す。名指しした id の ACL だけを token に渡す（名指しした既存のゲストと同じ考え方）。

### 4. PCI マッピングそのものを宣言する（段 3）

`ProxmoxPciMapping` という種類（kind）を足す。

- 中身は id と、ノードごとの装置（path、vendor:device、subsystem、IOMMU グループ）。
- 作るのは `POST /cluster/mapping/pci`、変えるのは `PUT`。権限は名指しした id の `Mapping.Modify`。
- 消すのは ADR 0013 のとおり、ホストでの承認だけにする。使っている VM があれば Blocked。
- 既にあるマッピングは、既存の VM と同じく **引き継ぐ**（印を description に足す、`adopt-mapping`）。

これで「どのノードのどの装置を、何と呼ぶか」というハードウェアの台帳が宣言に入る。GPU を別のノードに移すときは、マッピングのノードの項目を変えるだけでよい。

### 5. ホストの前提は、観測して確かめるだけ

- ホストの IOMMU・vfio・nouveau の設定は、宣言しない。理由は「範囲の外」に書いた。
- 代わりに guard が `hardware/pci` で結果（IOMMU グループがあるか、装置がどのドライバーに付いているか）を確かめ、足りなければ理由と手順書の場所を示して止める。
- 手順書は home-infra-mamela の `docs/` に置く。

将来ホストも Mamela で管理するなら、それは別の ADR にする（Proxmox ホストに mamelet を置くか、カーネルの引数のための審査済みの部品を作るか）。

### 6. 表で足していく項目（段 2 以降）

| 項目 | いつ効くか | 権限 | 用途 |
|---|---|---|---|
| `machine`（q35 / i440fx、版） | next-start | `VM.Config.HWType` | パススルーの前提 |
| `cpu`（型。`host`、`x86-64-v3` など） | next-start | `VM.Config.CPU` | 命令セット（AVX2 など）を VM に見せる |
| `balloon` | now | `VM.Config.Memory` | パススルーの VM では 0 にする |
| `numa` | next-start | `VM.Config.CPU` | |
| `agent`（qemu-guest-agent） | next-start | `VM.Config.Options` | 止める・IP を知る |
| `startup`（起動の順番と待ち） | now | `VM.Config.Options` | ホストの起動のとき、k3s の server を先に |
| `usbN`（USB のマッピング） | next-start | `VM.Config.HWType`、`Mapping.Use`（`/mapping/usb/<id>`） | PCI と同じ形 |
| LXC の `devN` | next-start | LXC の表 | LXC に GPU（`/dev/nvidia*`）を渡す |

各項目の権限は、表に入れるときに PVE 9.2 のハンドラー（`check_vm_modify_config_perm` など）で確かめ、権限の表に書く。上の権限の列は見込みである。

## VM の中と、home-infra-mamela の宣言

VM の中のドライバーは、核の部品（ADR 0016）で宣言する。mamela-proxmox の仕事ではない。

```emel
w1 = px.named_vm("monaka", Proxmox.ExistingVm(
  machine: Some(Proxmox.Q35),
  hostpci: Some([Proxmox.Hostpci(mapping: Proxmox.pci_mapping_of("gtx1060"), pcie: true, rombar: true, x_vga: false)]),
  ..Proxmox.existing_vm_of("k3s-worker-1", 211)))

## GPU のドライバーと、コンテナから使うための toolkit は w1 だけに
with gpu = nodes.Nodes([w1], ["NodeAptRepo", "NodePackage"]) {
  Nvidia.driver(gpu, w1, Nvidia.branch("580"))   ## 580 は Pascal を支える最後の系列。上げない
  Nvidia.container_toolkit(gpu, w1)
}
```

- **今の手作業の状態を引き継ぐ。** 最初の plan が in sync になるように、今入っているパッケージ名と版、今の `hostpci0` の値（マッピングか生の装置か）を観測して書く。生の装置で付けていれば、先にマッピングに付け替える（その切り替え自体が w1 の再起動を伴う）。
- **Control Plane の設定を変える。** w1 を `observe_only` から外す（ホストの設定で、このリポジトリにはない）。`mamela.caps` に足される操作（`configure-vm` の新しい項目、`NodePackage`）を `git diff mamela.caps` で審査する。
- **ドライバーを上げたあと。** カーネルのモジュールが変わるので `/run/reboot-required` が立ち、plan は警告（MAM-PLAN-0169）を出す。再起動は 2 章の `reboot-vm` で、K3s の順番に従う。
  - k3s は起動のときに nvidia のランタイムを見つける。toolkit を初めて入れたときは k3s の再起動が要る。これも同じ再起動で済ませる。
- **`Nvidia` の Pome。** 新しい小さな Pome にする。root を渡さず `nodes.Nodes` で絞って渡すので、信用しなくてよい（ADR 0022）。

## 段階

| 段 | 何を | 確かめること |
|---|---|---|
| 1 | 表（`vmconfig.go`）を作り、今の `cores`・`memory`・`onboot` を表に移す | plan が前後で変わらない。catalog の差分がない |
| 2 | `pending` の観測。`machine` と `hostpci`（既存のマッピングを名前で指す）。guard の 3 章。`delete` を表の項目に限って足す。`[[provider.proxmox.guard.mappings]]`（実装で段 3 から移した） | fakepve で、IOMMU なし・グループ共有・使用中・q35 でないもの・名指ししていないマッピングが Blocked（済み）。token が名指しした id の ACL しか持たない（済み）。検証の Proxmox で、手で作ったマッピングの付け外しと、pending → `reboot-vm`（未） |
| 3 | `ProxmoxPciMapping`（引き継ぎ・作る・変える）。`ProxmoxVM` も表を使う | マッピングの作成・変更が名指しした id の `Mapping.Modify` だけで済む |
| 4 | home-infra-mamela の w1 を引き継ぐ（in sync から始める）。`Nvidia` の Pome | 最初の plan が in sync。わざと版を変えて、警告と再起動の順番 |
| 5 | 6 章の項目を、使う順に表へ | 項目ごとに、表の 1 行と、権限の確認と、fakepve の試験 |

## 決めていないこと

- 今の w1 の `hostpci0` がマッピングか生の装置か（Proxmox で `qm config 211` を見る）。
- ホストの前提（IOMMU など）を、いつか宣言の対象にするか。その場合、mamelet を Proxmox ホストに置くか。
- ~~値の集合の項目（`hostpciN`）を族ごとに所有する案で、人が手で足した番号をどう扱うか~~ → hostpci0〜3 は宣言の並びが持ち、並びにないものは `configure-vm`（policy が自動にしなければ承認付き）で外す。hostpci4 以降・アドレス指定のものは `change-vm-device-by-address`（しない）（段 2）。
- `Nvidia` の Pome をどこに置くか（mamela の `pome/` か、別のリポジトリか）。
