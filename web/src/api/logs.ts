import apiClient from './client';

/**
 * 系统日志（只读）。
 *
 * 后端读的是 zap 落盘的文本日志文件（config.yaml 的 log.filename），
 * 不做内存缓存：重启会丢的日志，恰恰在最需要它的时候没有。
 */

export interface LogEntry {
    /** 原始时间串，如 2026-12-10 16:48:22.812 */
    time: string;
    /** DEBUG | INFO | WARN | ERROR；解析失败的行为空 */
    level: string;
    /** 调用位置，如 service/serial_service.go:271 */
    caller: string;
    msg: string;
    /** 结构化字段的原始 JSON 串，可能为空 */
    fields: string;
    /** 原始整行（多行堆栈等无法解析时，msg 与 raw 相同） */
    raw: string;
}

export interface LogFileInfo {
    path: string;
    size: number;
    /** 毫秒时间戳；文件不存在时为 0 */
    modTime: number;
    exists: boolean;
}

export interface LogResult {
    file: LogFileInfo;
    entries: LogEntry[];
    /** 本次实际扫过的行数（受尾部读上限约束） */
    scanned: number;
    /** true = 文件更长，只看了尾部片段 */
    truncated: boolean;
    /** 文件里出现过的级别，用于渲染筛选按钮 */
    levels: string[];
}

export interface LogQueryParams {
    /** 逗号分隔的级别，如 "WARN,ERROR"；空 = 全部 */
    level?: string;
    keyword?: string;
    limit?: number;
}

export const queryLogs = (params: LogQueryParams): Promise<LogResult> =>
    // 显式转成 Record：apiClient 的 params 收 Record<string, unknown>，
    // 而 interface 没有索引签名，不转过不去（TS2322）
    apiClient.get<LogResult>('/logs', {params: {...params} as Record<string, unknown>});

/**
 * 下载原始日志文件。
 *
 * 必须走 fetch 取 blob，而不是 `<a href="/api/logs/download">`：
 * 后者带不上 Authorization 头，会被 JWT 中间件 401 掉。
 * 而且直接下原文件（而非屏幕上这些行）才有意义——排查时想给人看的
 * 往往正是那些解析失败、页面上没显示出来的行。
 */
export async function downloadLogFile(): Promise<void> {
    const token = localStorage.getItem('token');
    const res = await fetch('/api/logs/download', {
        headers: token ? {Authorization: `Bearer ${token}`} : {},
    });
    if (!res.ok) {
        const text = await res.text().catch(() => '');
        throw new Error(text || `下载失败（HTTP ${res.status}）`);
    }
    const blob = await res.blob();
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = 'sms.log';
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
}
