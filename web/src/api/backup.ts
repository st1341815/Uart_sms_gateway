// 备份与恢复 API

const BASE_URL = '/api';

function authHeaders(): Record<string, string> {
    const token = localStorage.getItem('token');
    return token ? {Authorization: `Bearer ${token}`} : {};
}

async function readError(response: Response): Promise<string> {
    const text = await response.text().catch(() => '');
    if (!text) {
        return `HTTP ${response.status}`;
    }
    try {
        const data = JSON.parse(text);
        if (data && typeof data.error === 'string') {
            return data.error;
        }
    } catch {
        // 非 JSON 响应，直接返回文本
    }
    return text;
}

function handleUnauthorized(response: Response) {
    if (response.status === 401) {
        localStorage.removeItem('token');
        localStorage.removeItem('username');
        window.location.href = '/login';
    }
}

async function requestJson<T>(path: string, init: RequestInit = {}): Promise<T> {
    const response = await fetch(`${BASE_URL}${path}`, {
        ...init,
        headers: {...authHeaders(), ...(init.headers ?? {})},
    });
    handleUnauthorized(response);
    if (!response.ok) {
        throw new Error(await readError(response));
    }
    return (await response.json()) as T;
}

async function requestBlob(path: string): Promise<{ blob: Blob; fileName: string }> {
    const response = await fetch(`${BASE_URL}${path}`, {headers: authHeaders()});
    handleUnauthorized(response);
    if (!response.ok) {
        throw new Error(await readError(response));
    }
    const disposition = response.headers.get('Content-Disposition') ?? '';
    const match = /filename="?([^";]+)"?/i.exec(disposition);
    const fileName = match ? match[1] : `uart-sms-forwarder-backup-${Date.now()}.zip`;
    return {blob: await response.blob(), fileName};
}

export interface BackupMeta {
    app: string;
    formatVersion: number;
    appVersion: string;
    createdAt: number;
    hostname?: string;
    includeConfig: boolean;
    databaseSize: number;
    tables: Record<string, number>;
    note?: string;
}

export interface BackupConfigSummary {
    users: string[];
    oidcEnabled: boolean;
    // 多设备版：形如「英国漫游卡 (/dev/ttyACM2)」，空数组表示走自动检测
    devices: string[];
    databasePath: string;
    logFilename: string;
}

export interface BackupInspect {
    meta: BackupMeta;
    currentVersion: string;
    currentTables: Record<string, number>;
    tableCounts: Record<string, number>;
    restorableTables: string[];
    hasConfig: boolean;
    configSummary?: BackupConfigSummary;
    warnings: string[];
}

export interface RestoreResult {
    tables: Record<string, number>;
    configRestored: boolean;
    restartRequired: boolean;
    preRestoreBackup: string;
    configBackupFile?: string;
    warnings: string[];
}

export interface BackupHistoryItem {
    name: string;
    size: number;
    createdAt: number;
}

export interface BackupHistory {
    items: BackupHistoryItem[];
    directory: string;
}

// 导出备份并直接下载
export async function downloadBackup(includeConfig: boolean, note?: string): Promise<string> {
    const params = new URLSearchParams({includeConfig: String(includeConfig)});
    if (note) {
        params.set('note', note);
    }
    const {blob, fileName} = await requestBlob(`/backup/export?${params.toString()}`);
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url;
    link.download = fileName;
    document.body.appendChild(link);
    link.click();
    document.body.removeChild(link);
    URL.revokeObjectURL(url);
    return fileName;
}

// 预检备份包
export function inspectBackup(file: File): Promise<BackupInspect> {
    const form = new FormData();
    form.append('file', file);
    return requestJson<BackupInspect>('/backup/inspect', {method: 'POST', body: form});
}

// 从备份包恢复
export function restoreBackup(
    file: File,
    options: { password: string; restoreDatabase: boolean; restoreConfig: boolean },
): Promise<RestoreResult> {
    const form = new FormData();
    form.append('file', file);
    form.append('password', options.password);
    form.append('restoreDatabase', String(options.restoreDatabase));
    form.append('restoreConfig', String(options.restoreConfig));
    return requestJson<RestoreResult>('/backup/restore', {method: 'POST', body: form});
}

// 服务器上的恢复前自动备份
export function getBackupHistory(): Promise<BackupHistory> {
    return requestJson<BackupHistory>('/backup/history');
}

// 下载服务器上的自动备份
export async function downloadHistoryBackup(name: string): Promise<void> {
    const {blob} = await requestBlob(`/backup/history/${encodeURIComponent(name)}`);
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url;
    link.download = name;
    document.body.appendChild(link);
    link.click();
    document.body.removeChild(link);
    URL.revokeObjectURL(url);
}
