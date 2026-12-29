# Worker Skills 仓库

这个目录是你管理所有可分配给 Worker 的 Skills 的中央仓库。

## 目录结构

```
worker-skills/
├── README.md                  # 本文件
└── <skill-name>/
    └── SKILL.md               # Skill 的说明（必须包含 frontmatter，见下）
    └── scripts/               # （可选）Skill 附带的脚本
```

## SKILL.md 格式要求

每个 `SKILL.md` **必须**以 YAML frontmatter 开头。`name` 和 `description` 必填，`assign_when` 可选：

```yaml
---
name: <skill-name>
description: <一句话说明这个 skill 做什么>
assign_when: <可选；描述什么样的 Worker 应该拥有此 Skill，Manager 据此自动决定是否分配>
---
```

字段说明：
- `description`：简要说明 skill 的功能，供 Manager 和 human 快速了解
- `assign_when`：可选。用自然语言描述 Worker 的**角色特征**或**职责范围**，你在创建 Worker 时据此自动判断是否分配；不要写技术实现细节，只描述“什么样的人需要这个工具”
- 缺少 `assign_when` 的 Skill 不参与自动匹配，但管理员仍可将其明确分配给指定 Worker

## 分配与更新

请统一按 `/opt/agentteams/agent/skills/worker-management/references/skills-management.md` 操作。

当你为写歌、配乐或局部改歌分配制作人员时，可按需分配
[`happyshrimp-music`](happyshrimp-music/SKILL.md)。你需要为制作人员配置北京业务空间的
`HAPPYSHRIMP_BASE_URL` 和凭据引用 `HAPPYSHRIMP_API_KEY`，并确认该地域已开通 HappyShrimp 2.0。
工作台标签 `music` 只控制展示，不会自动授权或开通模型。

## 注意

- 内置 skills（`task-management`、`mcporter`、`find-skills`）由 Controller 自动分配，无需通过此目录管理
- 此目录中的 skills 由 Manager 统一维护，Worker 不能修改自己的 skills
- Worker 的 on-demand skill 分配记录在 Worker CR 的 `spec.skills`

## 内置 Skills

| Skill | 说明 |
|-------|------|
| `file-sync` | Worker 与 MinIO 的文件同步 |
| `task-management` | 任务接收、执行与提交 |
| `mcporter` | MCP Server 工具调用 |
| `find-skills` | 从 Agent Skills 生态系统发现和安装技能 |

### find-skills 配置

环境变量：
- `SKILLS_API_URL`：技能注册中心地址（可选，默认 `nacos://market.agentteams.io:80/public`；使用 `nacos://host[:port][/namespace]` 切换到其他 Nacos，端口默认 `8848`，namespace 从 URL path 解析）
