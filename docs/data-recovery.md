# DEEIX Chat 实例数据与恢复

SQLite 单机部署由应用配置决定数据库文件与本地对象目录。Docker 容器的绝对路径以 bind mount 对应到宿主机。用户、对话、消息、计费、内容索引、文件引用写入 SQLite。原文件和已经提取的文本保存在对象目录，通过 SQLite 的原件和提取文本路径关联。数据库还保存管理员上传图标的引用。

完整导出保留 SQLite 中的聊天、文件元数据、用量和向量索引，同时保留这些记录指向的对象。旧版对象键原样保留，跨版本不需要重命名附件。近期未知对象也保留，以照顾带本地扩展的部署。OpenRouter 定价缓存、上传暂存和内部系统事件可重新获取或不影响恢复。

## 查看和导出

新构建的服务二进制带 `deeix-chat data` 子命令。正式旧容器可继续运行，宿主机用项目的 `deeix-chat-data` 执行同一入口。源代码内可在 `backend/` 运行 `go run ./cmd/data-recovery --help`。

```bash
sudo deeix-chat-data check \
  --config /opt/deeix-chat/config.yaml \
  --sqlite /opt/deeix-chat/data/deeix.db \
  --storage /opt/deeix-chat/storage

sudo deeix-chat-data export \
  --config /opt/deeix-chat/config.yaml \
  --sqlite /opt/deeix-chat/data/deeix.db \
  --storage /opt/deeix-chat/storage \
  --compose /opt/deeix-chat/docker-compose.yml \
  --nginx /opt/deeix-chat/nginx-chat.kfjie.me.conf \
  --directory /path/to/new-private-package

sudo deeix-chat-data verify --directory /path/to/new-private-package
```

导出先固定在线 SQLite 视图，然后复制对象并核对文件在捕获期间的身份和内容。若操作期间文件集发生变化、附件缺失或与数据库中记录的尺寸/散列冲突，命令返回失败并移除不完整的包。重新运行可获得另一时间点的包。配置或环境文件含私有凭据，恢复包需加密保管。使用独立环境文件的实例应通过 `--environment` 同批保存该文件。

## 恢复

用该项目版本的工具校验包内 `manifest.json` 和每个文件，再用与源实例兼容的应用版本，在独立目录中配置：

- SQLite 使用包内 `data/deeix.db`。恢复库包含 WAL 中已提交的内容，直接使用单一数据库文件。
- 本地对象使用包内 `storage/` 及原有相对路径。配置中的存储根指向该目录或其容器挂载。
- 将 `config/config.yaml`、可选的 `config/runtime.env`、`deploy/` 放到相应部署位置。保持原有数据加密配置。

服务启动后先验证登录、历史对话、原始附件下载和已提取文件预览，再做版本升级。当前原生入口适用 SQLite 与本地存储；PostgreSQL 或 S3 部署应使用各自一致性快照方案。
