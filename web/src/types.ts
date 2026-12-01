// 与后端共用的数据结构定义（字段名与 Go 侧 json tag 一一对应）

/** t_config 配置项 */
export interface ConfigItem {
  id: number;
  key: string;
  value: string;
  remark: string;
  updated_at: string;
}

/** 发信记录（列表 body 为截断预览，全文经详情接口获取） */
export interface SendRecord {
  id: number;
  subject: string;
  body: string;
  sender_name: string;
  recipient_email: string;
  status: number;
  retry_count: number;
  error_msg: string;
  created_at: string;
  updated_at: string;
  sent_at: string | null;
}

/** 实时日志条目（后端 LogHub 输出） */
export interface LogEntry {
  seq: number;
  time: string;
  level: string;
  msg: string;
  attrs: { k: string; v: string }[];
}

/** /api/send 响应（含扩展字段：入库记录 id、服务器时间 p1、时区 p3） */
export interface SendResp {
  code: number;
  msg: string;
  cmd: string;
  p1: string;
  p3: number | string;
  id?: number;
}

/** 服务元信息（/api/admin/meta） */
export interface Meta {
  version: string;
  listen_port: number;
}
