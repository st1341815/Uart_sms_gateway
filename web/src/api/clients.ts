import apiClient from './client';

/** 一台注册过的安卓客户端（服务端 client_devices 的一行）。 */
export interface ClientDevice {
    id: string;
    fingerprint: string;
    model: string;
    osVersion: string;
    appVersion: string;
    username: string;
    status: 'active' | 'revoked';
    createdAt: number;
    updatedAt: number;
    lastSeenAt: number;
    lastIp: string;
}

/** 一次性注册码。状态是服务端按 UsedAt / ExpiresAt 推导出来的，不落库。 */
export interface RegisterCode {
    code: string;
    username: string;
    note: string;
    expiresAt: number;
    usedAt: number;
    usedBy: string;
    createdAt: number;
    status: 'unused' | 'used' | 'expired';
}

/**
 * 注册码列表。
 *
 * 服务端返回的数据按「已用 / 已过期 / 可用」混在一起并带上推导出的 status，
 * 所以前端不需要自己比时间——时钟差几分钟在这里就会变成「刚生成就显示过期」。
 */
export const listRegisterCodes = (limit = 50): Promise<{ codes: RegisterCode[]; total: number }> =>
    apiClient.get(`/clients/register-codes?limit=${limit}`);

/**
 * 生成一枚注册码。
 *
 * ⚠️ 返回的 `code` 是**整个 RegisterCode 对象**（不是字符串），
 * 取注册码本身要写 `res.code.code`。服务端 handler 里直接把 models.RegisterCode 塞进了 code 字段。
 */
export const createRegisterCode = (req: { note?: string }): Promise<{
    code: RegisterCode;
    validity: string;
    expiresAt: number;
}> => apiClient.post('/clients/register-codes', req);

export const revokeRegisterCode = (code: string) =>
    apiClient.delete<{ message: string }>(`/clients/register-codes/${code}`);

export const listClientDevices = (): Promise<{ devices: ClientDevice[]; total: number }> =>
    apiClient.get('/clients');

/** 吊销：下一次请求即 401，设备行保留为审计线索，可用新注册码重新注册。 */
export const revokeClientDevice = (id: string) =>
    apiClient.post<{ message: string }>(`/clients/${id}/revoke`);

/** 物理删除：给「删掉测试机」用。删了就没有审计记录。 */
export const deleteClientDevice = (id: string) =>
    apiClient.delete<{ message: string }>(`/clients/${id}`);
