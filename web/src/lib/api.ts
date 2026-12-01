// 统一 API 请求封装：后端约定 HTTP 200 + 业务 code（0=成功）；
// 网络错误 / 响应解析失败 / 业务失败统一抛 ApiError，页面侧 catch 后 toast 提示。
export class ApiError extends Error {
  code: number;
  constructor(code: number, msg: string) {
    super(msg);
    this.code = code;
  }
}

async function request<T>(url: string, init?: RequestInit): Promise<T> {
  let resp: Response;
  try {
    resp = await fetch(url, init);
  } catch {
    throw new ApiError(-1, "网络请求失败，请检查服务是否在运行");
  }
  if (resp.status === 404) {
    throw new ApiError(404, "接口不存在");
  }
  let body: { code: number; msg: string; data?: T };
  try {
    body = await resp.json();
  } catch {
    throw new ApiError(-1, `响应解析失败（HTTP ${resp.status}）`);
  }
  if (body.code !== 0) {
    throw new ApiError(body.code, body.msg || "请求失败");
  }
  return body.data as T;
}

// JSON 请求体构造
function withJSON(method: string, body: unknown): RequestInit {
  return {
    method,
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  };
}

export const api = {
  get: <T>(url: string) => request<T>(url),
  post: <T>(url: string, body?: unknown) => request<T>(url, withJSON("POST", body ?? {})),
  put: <T>(url: string, body?: unknown) => request<T>(url, withJSON("PUT", body ?? {})),
  del: <T>(url: string, body?: unknown) => request<T>(url, withJSON("DELETE", body ?? {})),
  // 原始响应（/api/send 含扩展字段且失败也需展示响应体，不做 code 判断）
  postRaw: async <T>(url: string, body?: unknown): Promise<T> => {
    let resp: Response;
    try {
      resp = await fetch(url, withJSON("POST", body ?? {}));
    } catch {
      throw new ApiError(-1, "网络请求失败，请检查服务是否在运行");
    }
    try {
      return (await resp.json()) as T;
    } catch {
      throw new ApiError(-1, `响应解析失败（HTTP ${resp.status}）`);
    }
  },
};
