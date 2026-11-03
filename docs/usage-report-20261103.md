# 用量报表v2发布与维护

## 变更记录

| 日期 | 版本 | 变更说明 |
|---|---|---|
| 2026-11-03 | r15.22 | 新增管理员report v2，单次有界SELECT生成UTC day/model/key；不改v1/计费/schema，原956前端资源保持。 |

源码b9b7b178，运行版本v0.13.2-carpool-r15.22-usage-report-20261103，Go1.26.10；镜像6813f5d97927b8ad32a2f2f9e911028d5e65c9e9040e830cdbd85ad207451d9a，程序7bdf0475f5277ddb3283d03554fde0cd765749b26723ba2ed32eb61c194e09be。

POST /api/log/usage/report沿AdminAuth/no-store及CARPOOL_USAGE_AGGREGATE_ENABLED；共享原2slot、5秒/MySQL4秒、10万行/64MiB other，4096总桶。三组完整scope/总和/max_created_at，失败无partial。model/controller/router整包test/vet及权限/限额/UTC/精确金额/v1回归通过。没有新增依赖或表结构。

生产基线r15.21内嵌956文件按程序recover manifest完全保留，本地dist不可信未使用。实际2209消费旧新三组五字段及时间全等，旧21.36秒新0.79–1.21秒。CP用户/admin接口200且结果一致；模型/Key快速结果含缓存。原options/pricing/schema/其他服务在NAPI切换阶段守卫比较不变；CP随后独立发布为usage-read-20261103-1。

回滚须先退CP前端后端到方案97，再退本NAPI至r15.21：serverB python3 /opt/carpool/releases/usage-report-newapi-20261103-1/newapi_metadata_release.py usage-report-newapi-20261103-1 rollback。目录new-api/保留baseline/候选程序、manifest、回执和旧容器，不复用历史更旧发布脚本退r15.17；不回写数据库。

完整证据与用户验收边界见[拼车发布记录](<E:/OtherPro/carpool-platform/docs/4-发布记录/部署记录-20261103.md>)、其verification/usage-read-20261103/。本轮无付费模型或额度写入，浏览器待用户。源码在feat/usage-report-20261103本地提交，尚未合并main/推送。
