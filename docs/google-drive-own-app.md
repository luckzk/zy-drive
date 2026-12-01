# Google Drive：创建自己的应用（推荐）

> 总览见 [README](README.md)。这里只讲 Google Drive 怎么建自己的 OAuth 应用、
> 以及在 ZyDrive 里怎么填。

## 为什么推荐自己的应用

ZyDrive 内置的一键授权用的是 ZyDrive 官方共享应用（公开客户端，PKCE，
换取时不带 Secret）。2026-12-01 实测：Google 的换取接口对这个客户端
要求 Secret，不带就报 `invalid_request: client_secret is missing.`，
一键授权走不通。同类产品（Alist、rclone）是把 Secret 烘进代码里，
但共用客户端用的人一多就会被 Google 限流甚至停用。所以咱们主推
自己的应用：你自己在 Google Cloud Console 建一个 OAuth 客户端，
ID 和 Secret 只存在你这台电脑上，不会被别人连累。

## 准备

- 一个 Google 账号（个人账号即可）。
- 打开 [Google Cloud Console](https://console.cloud.google.com/)。

## 步骤

### 1. 新建项目

1. 顶部项目下拉 → **新建项目**。
2. 项目名称填 `ZyDrive`，点**创建**，等项目建好后切到这个项目。

### 2. 启用 Google Drive API

1. 左侧 **API 和服务** → **库**。
2. 搜索 `Google Drive API`，点进去，点**启用**。

### 3. 配置 OAuth 同意屏幕

1. 左侧 **API 和服务** → **OAuth 同意屏幕**。
2. **User Type** 选**外部**，点**创建**。
3. 填应用信息：
   - **应用名称**：`ZyDrive`（填你自己的名字也行）
   - **用户支持电子邮件**：填你自己的邮箱
   - **开发者联系信息**：填你自己的邮箱
4. 点**保存并继续**。
5. **范围**页先不用加，点**保存并继续**（权限在第 5 步的数据访问里勾）。

### 4. 目标受众：把自己加为测试用户

1. 在 OAuth 同意屏幕的**目标受众**（Audience）页，点**添加用户**。
2. 输入你自己的 Google 账号邮箱，点**添加**。
   - 测试状态下，只有加为测试用户的账号能授权。以后发布应用后就不用了。

### 5. 数据访问：勾 Drive 权限

1. 在 OAuth 同意屏幕的**数据访问**（Data Access）页，点**添加或移除范围**。
2. 搜索并勾选 `https://www.googleapis.com/auth/drive`（完整访问 Drive）。
3. 点**更新**，再点**保存并继续**。

### 6. 创建 OAuth 客户端 ID（桌面应用）

1. 左侧 **API 和服务** → **凭据**。
2. 点 **+ 创建凭据** → **OAuth 客户端 ID**。
3. **应用类型**选**桌面应用**。
4. 名称填 `ZyDrive`，点**创建**。
5. 弹出的窗口里同时复制 **客户端 ID**（Client ID）和**客户端密钥**
   （Client Secret），保存下来。
   - 桌面应用类型不用填重定向 URI：Google 默认允许 `http://localhost`，
     ZyDrive 运行时用随机端口也能跳回。
   - 控制台页面位置如有变化，以控制台实际页面为准。

## 在 ZyDrive 里怎么填

1. 添加网盘 → 选 **Google Drive**，第 2 步默认就是**自己的应用**（带“推荐”）。
2. **OAuth 客户端 ID**栏粘贴第 6 步复制的客户端 ID。
3. 勾上**这个应用需要 Client Secret**，下面出现的**客户端密钥**栏粘贴
   客户端密钥。
   - Google 换取 Token 时要求 Secret，即使应用类型选了“桌面应用”也要填，
     不填会报 `client_secret is missing`。
4. 点**生成授权链接**，在浏览器里登录 Google 点允许；授权完浏览器会
   自动跳回 ZyDrive，code 自己换成 Token，不用复制。
   - 如果浏览器没跳回，再从地址栏复制 `code=` 后面的值，粘贴回来点
     “换取 Token”。
   - 勾上“生成授权链接时自动保存为我的应用”，下次添加这个网盘时选
     “自己的应用”就能直接用，不用重填。
5. 看到“连接测试通过”“Token 已换取成功”，填个名字，点**下一步**完成。

## 状态与上限

- 刚建好是**测试状态**：
  - 只有测试用户能授权。
  - Refresh Token **约 7 天过期**（过期后重新授权一次即可）。
- **发布应用**：在 OAuth 同意屏幕点**发布应用**，要走 Google 验证。Drive
  完整权限（`https://www.googleapis.com/auth/drive`）属于敏感范围，审核
  要提供应用说明与演示视频，通过后 Refresh Token 不再 7 天过期。
- 给别人用之前，先决定是保持测试状态（只给自己和少数测试用户），还是
  走发布验证。

## 常见报错

- 授权页报“此应用未经验证”：这是测试状态的正常提示，点**高级** →
  **前往 ZyDrive（不安全）**继续；发布验证通过后不再出现。
- 授权页报“access_blocked：此应用的请求被屏蔽”：登录的账号没加为测试
  用户，回第 4 步加。
- 换取时报 `client_secret is missing`：Secret 没填上——回第 6 步复制
  客户端密钥，在 ZyDrive 里勾上“这个应用需要 Client Secret”再填一次。
