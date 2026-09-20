# 中国移动云盘 `personal_new` 接口核对报告

> 核对日期：2026-09-19  
> 核对对象：已登录的中国移动云盘 Web 页面 `https://yun.139.com/w/#/index`  
> 核对方式：Chrome DevTools Network；先只读刷新目录核对接口，再在用户指定的专用测试目录执行受控上传、下载、Range 读取和移入回收站验证
> 安全说明：报告不保存、不展示 Authorization、Cookie、`mcloud-sign` 签名值、文件 ID 原值或文件内容。

## 1. 结论摘要

当前账号页面确认使用的是 `personal_new` 文件 API。最重要的实测结果是：

```text
POST https://personal-kd-njs.yun.139.com/hcy/file/list
```

该请求返回 HTTP 200，响应业务码为 `0000`，根目录和子目录均使用同一个接口，通过 `parentFileId` 区分目录。

当前 JuiceFS 实现的接口路径和请求模型与 OpenList 的 `personal_new` 逻辑基本一致，但存在一个上线前必须处理的差异：

```text
当前代码默认： https://yun.139.com/file/list
当前浏览器实测：动态业务域名 + /hcy/file/list
```

当前代码虽然支持通过 `api-host` 手工传入带 `/hcy` 的地址，但默认配置没有实现 OpenList 的动态路由发现，因此不能把当前默认配置视为已经完成真实账号联调。建议将“路由发现 + 动态业务 Host 缓存/刷新”列为 P0 修正项。

本报告先完成了只读接口核对；随后在用户明确指定的 `NAS/测试目录` 中使用两份临时测试文件完成了受控上传、下载和删除验证，并在 `全部/互联网资源/Windows 11（26H1）2026年6月更新` 的首个 7.56GB ISO 上完成了短时效下载 URL 的首段和非首段 Range 读取验证。除这两份临时文件外，没有操作其他个人文件。

## 2. 浏览器实测接口

### 2.1 文件列表

| 项目 | 实测结果 |
| --- | --- |
| 方法 | `POST` |
| URL | `https://personal-kd-njs.yun.139.com/hcy/file/list` |
| HTTP 状态 | `200 OK` |
| Content-Type | `application/json` |
| 根目录 `parentFileId` | `/` |
| 子目录 `parentFileId` | 上级目录返回的 `fileId` |
| 分页 | `pageInfo.pageSize` + `pageInfo.pageCursor` |
| 排序 | `orderBy: "updated_at"`，`orderDirection: "DESC"` |

根目录请求载荷：

```json
{
  "imageThumbnailStyleList": ["Small", "Large"],
  "orderBy": "updated_at",
  "orderDirection": "DESC",
  "pageInfo": {
    "pageSize": 100,
    "pageCursor": null
  },
  "parentFileId": "/"
}
```

进入已有子目录后，除 `parentFileId` 替换为该目录的 `fileId` 外，载荷结构保持不变。本次根目录和子目录均返回成功。

响应结构实测为：

```json
{
  "success": true,
  "code": "0000",
  "message": "请求成功",
  "data": {
    "items": [
      {
        "fileId": "<redacted>",
        "parentFileId": "<redacted-or-/>",
        "name": "<redacted>",
        "type": "folder|file",
        "category": "folder|<file-category>",
        "size": 0,
        "createdAt": "<RFC3339-like timestamp>",
        "updatedAt": "<RFC3339-like timestamp>",
        "contentHash": "<optional>",
        "contentHashAlgorithm": "<optional>"
      }
    ],
    "nextPageCursor": "<optional>"
  }
}
```

实际返回还包含缩略图、审核、标签和地址等字段。JuiceFS 对象后端只需要保留 `fileId`、名称、类型、大小、更新时间和内容哈希等字段，未知字段应忽略。

### 2.2 页面初始化相关请求

页面刷新期间还观察到以下请求，均返回 HTTP 200：

| 接口 | 用途判断 | 是否属于 JuiceFS 核心对象接口 |
| --- | --- | --- |
| `/user/getUser` | 获取当前用户信息 | 否，登录态/页面初始化 |
| `/user/disk/getPersonalDiskInfo` | 获取个人盘信息 | 否，可作为辅助诊断 |
| `/user/disk/quota/detail` | 获取容量信息 | 否，非对象读写必需 |
| `/user/userPrivacyAgreement` | 隐私协议状态 | 否 |
| `/yun/mcloud/cdn/static/file/cdn_config.json` | CDN 配置 | 可能影响下载链路，但不是对象元数据接口 |
| `/adaptor/encrypt/publicKey` | 公钥/加密初始化 | 否，页面初始化相关 |

这些请求不能替代动态业务 Host 发现，也不应被误当作 JuiceFS 对象 CRUD 接口。

## 3. 鉴权与请求头

文件列表请求的关键请求头已确认如下，敏感值已脱敏：

```text
Authorization: Basic <redacted>
mcloud-sign: <timestamp>,<random>,<digest>
Content-Type: application/json;charset=UTF-8
Origin: https://yun.139.com
Referer: https://yun.139.com/
CMS-DEVICE: default
mcloud-channel: 1000101
mcloud-client: 10701
mcloud-version: 7.18.0
x-SvcType: 1
Inner-Hcy-Router-Https: 1
X-Yun-Api-Version: v1
```

请求还带有设备、客户端来源、网络和渠道字段。它们属于私有协议的一部分，不能把浏览器里的完整 Header 或 Authorization 直接写进仓库、日志或测试输出。

OpenList 当前源码使用同样的签名思路：对 JSON body 做 URL 编码、按字节排序、Base64 和多次 MD5，最后生成大写摘要，并以 `timestamp,random,digest` 形式放入 `mcloud-sign`。参考实现见 [OpenList 139 util.go](https://github.com/OpenListTeam/OpenList/blob/main/drivers/139/util.go#L149-L218)。

当前 JuiceFS 实现的 `yun139Sign` 算法与该逻辑一致，但固定的客户端版本字段仍是旧值，建议将客户端版本/设备信息集中配置，并通过实测请求回归确认服务端是否继续接受旧值。

## 4. OpenList 参考接口清单

以下接口来自 OpenList `personal_new` 驱动源码；本次真实账号联调结果见第 7 节，尚未执行的能力仍明确标记为未实测。

| 能力 | 相对路径 | 主要载荷/返回 | 本次状态 |
| --- | --- | --- | --- |
| 列目录 | `/file/list` | `parentFileId`、游标分页、排序字段 | 已实测，实际 Host 带 `/hcy` |
| 获取下载地址 | `/file/getDownloadUrl` | `{ "fileId": "..." }`；返回 `data.cdnUrl`、`data.cdnSwitch`、`data.url` | 已实测，返回短时效 `url` |
| 创建目录 | `/file/create` | `parentFileId`、`name`、`type: "folder"`、`fileRenameMode` | OpenList 参考，未实测 |
| 创建上传任务 | `/file/create` | SHA-256、大小、`partInfos`、父目录、文件名 | 已实测，HTTP 200 |
| 获取后续分片 URL | `/file/getUploadUrl` | `fileId`、`uploadId`、后续 `partInfos` | OpenList 参考，未实测 |
| 完成上传 | `/file/complete` | 内容哈希、`fileId`、`uploadId` | 已实测，HTTP 200 |
| 分片上传 | 响应中的临时 `uploadUrl` | HTTP `PUT`，`application/octet-stream` | 已实测，HTTP 200 |
| 移动 | `/file/batchMove` | `fileIds`、`toParentFileId` | OpenList 参考，未实测 |
| 复制 | `/file/batchCopy` | `fileIds`、`toParentFileId` | OpenList 参考，未实测 |
| 删除到回收站 | `/recyclebin/batchTrash` | `fileIds` | 已实测，HTTP 200，业务码 `0000`，目录已刷新为空 |

OpenList 的 `personal_new` 上传实现还说明：默认分片大小为 100 MiB，超过 30 GiB 时使用 512 MiB；单次先申请最多 100 个分片 URL，剩余分片通过 `/file/getUploadUrl` 分批申请，然后执行 complete。参考 [OpenList 139 driver.go](https://github.com/OpenListTeam/OpenList/blob/main/drivers/139/driver.go#L657-L821)。

列表、下载、创建、移动、复制和删除的个人新盘路径与请求模型可分别参考 [OpenList driver.go](https://github.com/OpenListTeam/OpenList/blob/main/drivers/139/driver.go#L193-L319) 和 [OpenList util.go](https://github.com/OpenListTeam/OpenList/blob/main/drivers/139/util.go#L897-L979)。

## 5. 当前 JuiceFS 实现差异

### 5.1 P0：缺少动态路由发现

OpenList 在初始化阶段调用：

```text
POST https://user-njs.yun.139.com/user/route/qryRoutePolicy
```

并从返回的 `routePolicyList` 中选择 `modName == "personal"` 的 `httpsUrl`。当前浏览器实测得到的个人盘业务地址正是动态域名，并且包含 `/hcy` 路径前缀。

当前实现只支持：

```text
?api-host=https://personal-kd-njs.yun.139.com/hcy
```

不支持自动查询和刷新该地址。应至少补齐：

1. 初始化时查询 personal 路由；
2. 将 `httpsUrl` 的 Host 和 Path 一起保存，不能只保存 Host；
3. 业务请求遇到 401、路由失效或明显的 Host 错误时重新查询一次并重试；
4. 保证并发请求只触发一次路由刷新；
5. 测试不把当前实测域名硬编码为永久地址。

OpenList 的路由发现入口见 [OpenList util.go](https://github.com/OpenListTeam/OpenList/blob/main/drivers/139/util.go#L220-L271)，个人盘请求通过动态 Host 拼接 `/file/...` 路径见 [OpenList util.go](https://github.com/OpenListTeam/OpenList/blob/main/drivers/139/util.go#L865-L879)。

本轮在当前已登录 Chrome 中继续做了动态路由核对：刷新页面并只清理页面缓存键 `routerInfo` 后，没有观察到页面再次发出 `qryRoutePolicy`；随后对上述路由接口做了不带浏览器完整应用头的直接探测，HTTP 层返回 200，但业务码为 `01000004`，提示 `x-yun-app-key` 规则不正确。由此只能确认路由接口可达，尚未取得成功的 `routePolicyList`，也没有完成从 `personal` 路由提取 `httpsUrl` 并驱动文件请求的端到端验证。本项不能计为动态路由发现已完成，后续应补齐应用头契约或在脱敏 fixture 中覆盖该流程。

### 5.2 P1：默认配置与实测地址不一致

当前文档示例使用：

```text
https://yun.139.com?root-id=%2F&max-uploads=2
```

该地址在当前浏览器抓包结果中没有直接承载 `personal_new` 文件列表请求。短期临时联调可以使用带路径前缀的 `api-host`，但正式方案应依赖路由发现，而不是要求用户手工复制动态地址。

### 5.3 已对齐的部分

- `file/list` 的请求字段和游标分页模型已经与实测和 OpenList 对齐；
- `parentFileId` 支持根目录 `/` 和子目录 `fileId`；
- 响应顶层 `success/code/message/data` 及 `nextPageCursor` 已建模；
- `file/create`、分片 URL、`file/complete`、下载 URL 和回收站删除路径已按 OpenList 参考实现建模；
- `mcloud-sign` 的签名算法已按 clean-room 方式实现，没有复制 OpenList 代码；
- 代码中的临时 URL、Range、冲突和幂等校验方向符合设计目标。

## 6. 质量保证建议

### 6.1 不应使用真实账号做自动化写测试

真实账号只适合做人工、一次性的只读核对。自动化测试应使用脱敏 fixture 或 `httptest.Server`，覆盖：

- 根目录和子目录列表；
- `nextPageCursor` 多页遍历及游标不前进保护；
- 路由响应中没有 personal 路由、Host 带路径前缀、路由刷新并发合并；
- Authorization 和 `mcloud-sign` 只验证格式，禁止把真实值写入断言消息；
- create 返回 `exist`、自动改名、缺少 upload task；
- 获取后续分片 URL、分片失败重试和 complete 不确定结果；
- 下载 URL 的 CDN 选择、HTTP 206/Content-Range 校验和 URL 失效重签；
- 删除不存在对象的幂等行为；
- `fileId` 缓存失效后重新列目录。

### 6.2 建议增加的实测验证顺序

在得到一个明确授权的专用测试目录和测试文件后，按以下顺序进行最小化联调：

1. 路由查询（当前浏览器联调仍未取得成功响应）；
2. 根目录列表；
3. 测试目录列表；
4. 上传一个小型随机文件；
5. Head、Get 全量和 Get Range；
6. 重复 Put 验证幂等/冲突；
7. 删除测试文件并确认回收站语义。

本次已完成列表、上传、分片 PUT、complete、下载地址签发、实际下载校验、两个不同偏移的 Range 读取和删除到回收站验证；动态路由成功响应、超大文件分片续传和 `/file/getUploadUrl` 仍未在真实账号上验证。

## 7. 临时目录真实联调结果

在用户指定的 `NAS/测试目录` 中完成了两次受控测试文件上传。测试文件只包含固定的 ASCII 文本，不包含用户资料或业务数据。

| 测试项 | 结果 |
| --- | --- |
| `/file/create` | HTTP 200，业务码 `0000` |
| 创建载荷 | 包含 SHA-256、大小、父目录 ID、文件名、`partInfos`、`fileRenameMode: auto_rename` |
| 创建响应 | 返回 `fileId`、`uploadId`、`partInfos` 和临时 `uploadUrl` |
| EOS 分片上传 | HTTP `PUT`，`application/octet-stream`，HTTP 200 |
| 分片完整性 | EOS 返回的 SHA-256 与本地计算值一致 |
| `/file/complete` | HTTP 200，业务码 `0000` |
| 完成响应 | 返回文件元数据、大小和 SHA-256 |
| `/file/getDownloadUrl` | HTTP 200，业务码 `0000`，返回短时效下载 URL 和过期时间 |
| 下载完整性 | 下载文件大小 109 字节，SHA-256 与上传前一致 |
| Win11 目录下载地址 | `全部/互联网资源/Windows 11（26H1）2026年6月更新` 中首个 7.56GB ISO 的 `/file/getDownloadUrl` 返回 HTTP 200 |
| EOS 首段 Range | `bytes=0-1048575` 返回 HTTP 206；`Content-Range: bytes 0-1048575/8112902144`；`Content-Length: 1048576` |
| EOS 非首段 Range | `bytes=1048576-2097151` 返回 HTTP 206；`Content-Range: bytes 1048576-2097151/8112902144`；`Content-Length: 1048576` |
| EOS Range 能力标识 | 响应头包含 `Accept-Ranges: bytes`，两段返回内容长度均为 1 MiB 且内容摘要不同 |
| 完整 ISO 下载 | 未执行；DevTools 阻断了完整下载请求，避免传输 7.56GB |
| `/recyclebin/batchTrash` | HTTP `POST` 200，业务码 `0000`；请求包含两个测试文件 ID，响应 `success: true` |
| 删除后目录刷新 | `/file/list` HTTP 200；`NAS/测试目录` 显示暂无文件 |

本次实际捕获的核心路径为：

```text
POST .../hcy/file/create
PUT  <EOS 临时 uploadUrl>
POST .../hcy/file/complete
POST .../hcy/file/getDownloadUrl
GET  <EOS 临时 downloadUrl>
POST .../hcy/recyclebin/batchTrash
```

浏览器上传请求的 `contentType` 字段显示为 `application/oct-stream`，而临时 EOS PUT 使用标准的 `application/octet-stream`；两者均被当前服务接受。当前 JuiceFS 实现采用标准 MIME 值，暂不建议仅凭该字段差异修改实现，但应保留兼容性回归测试。

由于测试文件很小，只返回了第 1 个分片的上传地址，没有触发 `/file/getUploadUrl`。该接口仍需要用超过 100 个分片的受控文件单独验证，或使用脱敏 fixture 验证请求构造和分页逻辑。

## 8. 系统性改进清单

### P0：合并前必须完成

1. **动态路由发现**：实现 `user/route/qryRoutePolicy`，保存 personal 路由的完整 Scheme、Host 和 Path；启动时查询，路由失效时只允许并发合并后刷新一次。
2. **修正默认连接策略**：默认配置不能只指向 `https://yun.139.com`；应由路由查询产生实际业务 Host，`api-host` 只保留为诊断和测试覆盖入口。
3. **凭证安全**：Authorization、Cookie、`mcloud-sign`、临时上传/下载 URL 禁止进入日志、错误消息、HAR、测试 fixture 和报告；命令行参数帮助文档也要明确脱敏要求。
4. **真实协议 fixture**：保存不含凭证和签名的脱敏 `list`、`create`、`complete`、`getDownloadUrl`、路由响应样本，单元测试验证字段兼容和未知字段容忍。
5. **联调门禁**：增加一个显式的 live-test 开关和专用测试目录配置，默认测试只能访问 mock 服务，避免普通单元测试误操作真实网盘。

### P1：稳定性与数据正确性

1. **分片续传路径**：验证超过 100 个分片时的 `/file/getUploadUrl` 分批申请、分片排序、失败重试、取消和 complete；覆盖服务端返回分片顺序变化。
2. **下载 Range**：已通过真实短时效下载 URL 验证首段和非首段各 1 MiB 的 `206`、`Content-Range`、长度和偏移；仍需在 JuiceFS 客户端集成层补充多段顺序读取、尾段读取、URL 过期后重新签发以及断点续传测试。
3. **幂等与冲突**：覆盖 create 返回 `exist`、自动改名、重复 complete、网络超时后查询、同 key 同内容和同 key 不同内容等场景。
4. **fileId 缓存恢复**：缓存失效、目录被外部修改或返回 404 时重新 list 并校验名称、父目录、类型和哈希，禁止把缓存当作权威数据源。
5. **错误分类**：区分认证失效、路由失效、限流、临时 URL 失效、对象不存在、内容冲突和远端结构被破坏，分别设置重试与终止策略。
6. **并发控制**：分别限制控制面 API、账号级上传和分片上传并发；增加超时、退避、上下文取消和连接复用测试。

### P2：工程质量与可运维性

1. **指标**：记录请求耗时、状态码、重试次数、分片成功率和 URL 重签次数，但对路径中的 fileId、上传/下载 URL 和所有鉴权头脱敏。
2. **版本兼容**：将客户端版本、设备信息和渠道字段集中配置，针对服务端版本变化增加协议回归测试。
3. **容量与生命周期**：增加临时未完成上传任务的发现、告警和清理策略，明确回收站删除与永久删除的语义。
4. **文档**：明确 `personal_new`、动态 Host、实验性定位、测试目录要求、备份风险和不支持 multipart 暴露等限制。
5. **发布门槛**：至少通过对象存储通用测试、race、vet、构建检查、脱敏日志检查，以及一次专用测试目录上的小文件 live smoke test，才允许标记为可试用版本。

## 9. 清理状态与最终判断

本轮创建的两个临时测试文件已从 `NAS/测试目录` 清理：

```text
yun139-interface-test-20260919.txt
yun139-interface-test-upload-2-20260919.txt
```

删除接口实测为：

```text
POST .../hcy/recyclebin/batchTrash
请求载荷：{ "fileIds": ["<redacted>", "<redacted>"] }
响应：HTTP 200，success: true，code: "0000"
```

该操作是移入回收站，不是永久删除；删除后页面自动调用 `/file/list` 刷新目录并显示暂无文件。当前证据已经证明：动态 personal Host、文件创建、EOS 分片上传、上传完成、下载地址签发、实际下载校验、首段/非首段 Range 读取和回收站删除均可工作；尚未完成的重点是动态路由成功响应及自动发现、超过 100 分片的 `/file/getUploadUrl`，以及客户端层对 Range 分段下载的完整集成。

当前版本仍应保持实验性定位，不应作为生产主存储或唯一数据副本。
