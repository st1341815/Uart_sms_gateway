// 短信记录
export interface TextMessage {
    id: string;
    from: string;
    to: string;
    content: string;
    type: 'incoming' | 'outgoing';
    status: 'received' | 'sending' | 'sent' | 'failed' | 'pending' | 'unknown';
    /** 收发该消息的设备 ID（sms1/sms2...）。历史数据（字段引入前）为 undefined */
    deviceId?: string;
    timestamp: number;
    createdAt: number;
    updatedAt: number;
    /**
     * 这条消息是否未读（只有 incoming 才可能为 true）。
     *
     * 不是消息上的持久化标记：后端按「会话已读位点」与 (createdAt, id) 比较算出来，
     * 只在会话消息接口（GET /api/messages/conversations/:peer/messages）里填充。
     * 未读位点一推进（标记已读），下次拉取就会变成 false。
     */
    unread?: boolean;
}

// 查询结果
export interface ListResult {
    total: number;
    items: TextMessage[];
}

// 统计信息
export interface Stats {
    totalCount: number;
    incomingCount: number;
    outgoingCount: number;
    todayCount: number;
}

// 发送短信请求（支持多设备）
export interface SendSMSRequest {
    to: string;
    content: string;
    /** 必填：短信只会从所选设备发出（避免误用境外漫游卡产生国际资费） */
    device_id: string;
}

// 设置飞行模式请求
export interface SetFlymodeRequest {
    enabled: boolean;
    device_id?: string;  // 可选
}

// 移动网络信息（来自 Lua 脚本的 get_mobile_info 函数）
export interface MobileInfo {
    sim_ready: boolean;          // SIM卡是否就绪
    iccid: string;               // SIM卡 ICCID
    imsi: string;                // IMSI
    rssi: number;                // 信号强度 (dBm)
    signal_level: number;        // 信号等级 (0-31)
    signal_desc: string;         // 信号描述 (强/中/弱/无信号)
    is_registered: boolean;      // 是否已注册网络
    is_roaming: boolean;         // 是否漫游
    operator: string;            // 运营商英文简称
    csq: number;
    rsrp: number;
    rsrq: number;
    number: number;
    uptime: number;              // 开机时长 (毫秒)
}

// 设备状态响应（来自 Lua 脚本的 status_response）
export interface DeviceStatus {
    type: string;                // 消息类型: "status_response"
    timestamp: number;           // 时间戳
    mem_kb: number;              // 内存使用 (KB)
    flymode: boolean;            // 飞行模式是否启用
    mobile: MobileInfo;          // 移动网络信息
    port_name: string;           // 串口名称
    connected: boolean;          // 串口连接状态
    version: string;             // Lua 版本
}

// ===== 多设备支持 =====

// 设备配置
export interface DeviceConfig {
    id: string;           // 设备唯一标识
    name: string;         // 设备名称
    port: string;         // 串口路径
    description?: string; // 可选描述
    enabled: boolean;     // 是否启用
}

// 设备状态摘要
export interface DeviceStatusSummary {
    id: string;
    name: string;
    port: string;
    connected: boolean;
    flymode: boolean;
    iccid?: string;
    imsi?: string;
    operator?: string;
    phoneNumber?: string;
    signal?: number;
    /** 参考信号接收功率 (dBm，-140 ~ -44)。4G 下比 CSQ 更能反映真实信号质量；未上报时缺省 */
    rsrp?: number;
    isRoaming?: boolean;
}

// 所有设备状态响应
export interface AllDevicesStatusResponse {
    devices: DeviceStatusSummary[];
    total: number;
}

// 设备列表响应
export interface DevicesListResponse {
    devices: DeviceConfig[];
    total: number;
}

// 手机号码响应
export interface PhoneNumberResponse {
    type: string;
    timestamp: number;
    phone_number: string;
}

// 会话信息
export interface Conversation {
    peer: string;              // 对方号码
    /** 该会话归属的收发设备（sms1/sms2...）。历史数据（字段引入前）为空串 */
    deviceId: string;
    lastMessage: TextMessage;  // 最后一条消息
    messageCount: number;      // 消息总数
    unreadCount: number;       // 未读数量
}
