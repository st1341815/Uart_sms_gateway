import apiClient from './client';
import type {Stats, Conversation, TextMessage} from './types';

// 获取统计信息
export const getStats = (): Promise<Stats> => {
    return apiClient.get('/messages/stats');
};

// 获取会话列表（按「设备 + 对方号码」分组）
export const getConversations = (): Promise<Conversation[]> => {
    return apiClient.get('/messages/conversations');
};

/** 标记已读后的会话状态（后端 MarkReadResult） */
export interface MarkReadResult {
    peer: string;
    deviceId: string;
    /** 标记之后的真实未读数：标记的同时恰好又来新短信时它仍大于 0 */
    unreadCount: number;
    /** false = 位点没前进（重复请求/回放，或会话里没有可读的消息） */
    advanced: boolean;
}

/**
 * 把某个会话标记为已读（网页端「打开会话即已读」/ 手动标记都走它）。
 *
 * 未读数的唯一真相是会话已读位点：不调这个接口，顶栏的未读永远不会消。
 * deviceId 传空串 = 历史数据那条空设备会话；messageId 省略 = 读到最新一条。
 * 位点只前进不回退，所以重复调用是安全的。
 */
export const markConversationRead = (
    peer: string,
    deviceId?: string,
    messageId?: string,
): Promise<MarkReadResult> => {
    return apiClient.post(`/messages/conversations/${encodeURIComponent(peer)}/read`, {
        device_id: deviceId ?? '',
        message_id: messageId ?? '',
    });
};

/** 把全部会话（或指定卡的全部会话）标记为已读，返回被推进的会话数 */
export const markAllRead = (deviceId?: string): Promise<{ updated: number }> => {
    return apiClient.post('/messages/conversations/read-all', {device_id: deviceId ?? ''});
};

// 获取指定会话的所有消息
// deviceId 传空则返回「所有卡与对方的会话」；带上则只返回该卡的那条通信线
export const getConversationMessages = (peer: string, deviceId?: string): Promise<TextMessage[]> => {
    const suffix = deviceId ? `?device_id=${encodeURIComponent(deviceId)}` : '';
    return apiClient.get(`/messages/conversations/${encodeURIComponent(peer)}/messages${suffix}`);
};

// 删除单条短信
export const deleteMessage = (id: string) => {
    return apiClient.delete(`/messages/${id}`);
};

// 删除整个会话（与某个联系人在某张卡上的所有消息）
export const deleteConversation = (peer: string, deviceId?: string) => {
    const suffix = deviceId ? `?device_id=${encodeURIComponent(deviceId)}` : '';
    return apiClient.delete(`/messages/conversations/${encodeURIComponent(peer)}${suffix}`);
};

// 清空所有短信
export const clearMessages = () => {
    return apiClient.delete('/messages');
};