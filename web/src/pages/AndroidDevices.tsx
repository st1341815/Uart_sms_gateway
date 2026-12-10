import { useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { toast } from 'sonner';
import {
    Ban,
    Check,
    Copy,
    Eye,
    EyeOff,
    Loader2,
    Plus,
    ShieldCheck,
    Smartphone,
    Trash2,
    X,
} from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Card, CardContent } from '@/components/ui/card';
import { PageHeader } from '@/components/PageHeader';
import {
    createRegisterCode,
    deleteClientDevice,
    listClientDevices,
    listRegisterCodes,
    revokeClientDevice,
    revokeRegisterCode,
    type ClientDevice,
    type RegisterCode,
} from '../api/clients';
import { cn, shortId } from '@/lib/utils';

const inputClass =
    'h-9 w-full rounded-md border border-line bg-surface-2 px-3 text-sm text-fg outline-none placeholder:text-fg-3 focus:border-brand focus:bg-surface';

function copy(text: string, okMsg = '已复制') {
    navigator.clipboard?.writeText(text).then(
        () => toast.success(okMsg),
        () => toast.error('复制失败，请手动选择'),
    );
}

/** 点「显示」后多久自动重新打码：页面开着忘了关，码就一直明晃晃挂着。 */
const REVEAL_SECONDS = 15;

/**
 * 注册码掩码：只留 `rc_` + 6 位，够认出「是哪一张」，其余全部盖住。
 *
 * 完整的码是能直接注册一台手机的准入凭证，页面默认绝不明文铺开——
 * 路过看一眼、截图发出去、投屏到会议室大屏，都等于把码送人。
 * 要用就点「复制」（剪贴板里是完整的），要手输再点「显示」。
 */
const maskCode = (code: string): string =>
    `${code.slice(0, 10)}${'•'.repeat(Math.max(8, code.length - 10))}`;

/** 相对时间：注册码只有 5 分钟寿命，说「3 分钟前」比「12:04」有用 */
const fmtTime = (ms?: number): string => {
    if (!ms) return '—';
    const d = new Date(ms);
    const p = (n: number) => String(n).padStart(2, '0');
    return `${d.getMonth() + 1}/${d.getDate()} ${p(d.getHours())}:${p(d.getMinutes())}`;
};

const remainMinutes = (expiresAt: number): number =>
    Math.max(0, Math.floor((expiresAt - Date.now()) / 60000));

export default function AndroidDevices() {
    const qc = useQueryClient();
    const [showForm, setShowForm] = useState(false);
    const [note, setNote] = useState('');
    const [issued, setIssued] = useState<RegisterCode | null>(null);
    // 哪些码当前被点开了。以 code 为 key：列表 30 秒刷新一次也不会丢。
    const [revealed, setRevealed] = useState<Record<string, boolean>>({});
    const revealTimers = useRef<Record<string, number>>({});

    const toggleReveal = (code: string) => {
        const timer = revealTimers.current[code];
        if (timer) {
            window.clearTimeout(timer);
            delete revealTimers.current[code];
        }
        if (revealed[code]) {
            setRevealed((p) => ({ ...p, [code]: false }));
            return;
        }
        setRevealed((p) => ({ ...p, [code]: true }));
        revealTimers.current[code] = window.setTimeout(() => {
            delete revealTimers.current[code];
            setRevealed((p) => ({ ...p, [code]: false }));
        }, REVEAL_SECONDS * 1000);
    };

    useEffect(
        () => () => {
            Object.values(revealTimers.current).forEach((t) => window.clearTimeout(t));
            revealTimers.current = {};
        },
        [],
    );

    const { data: devResp, isLoading: devLoading } = useQuery({
        queryKey: ['client-devices'],
        queryFn: listClientDevices,
        refetchInterval: 30000,
    });
    const { data: codeResp } = useQuery({
        queryKey: ['register-codes'],
        queryFn: () => listRegisterCodes(50),
        refetchInterval: 30000,
    });

    const devices = useMemo(() => devResp?.devices ?? [], [devResp]);
    const codes = useMemo(() => codeResp?.codes ?? [], [codeResp]);
    // 刚生成的那张码正在顶部大卡片里展示（且只显示这一次），
    // 列表里再铺一遍就是同一串码出现两次——排除掉它。
    const pendingCodes = useMemo(
        () => codes.filter((c) => c.code !== issued?.code),
        [codes, issued],
    );
    const activeDevices = devices.filter((d) => d.status === 'active');

    const createMut = useMutation({
        mutationFn: createRegisterCode,
        onSuccess: (res) => {
            // 服务端把整个 RegisterCode 放在 code 字段里，不是字符串
            setIssued(res.code);
            setShowForm(false);
            setNote('');
            qc.invalidateQueries({ queryKey: ['register-codes'] });
            toast.success('注册码已生成，5 分钟内有效');
        },
        onError: (e: unknown) => toast.error(e instanceof Error ? e.message : '生成失败'),
    });

    const revokeCodeMut = useMutation({
        mutationFn: revokeRegisterCode,
        onSuccess: () => {
            qc.invalidateQueries({ queryKey: ['register-codes'] });
            toast.success('已撤回');
        },
        onError: (e: unknown) => toast.error(e instanceof Error ? e.message : '撤回失败'),
    });

    const revokeDevMut = useMutation({
        mutationFn: revokeClientDevice,
        onSuccess: () => {
            qc.invalidateQueries({ queryKey: ['client-devices'] });
            toast.success('已吊销，该设备下次请求即被拒');
        },
        onError: (e: unknown) => toast.error(e instanceof Error ? e.message : '吊销失败'),
    });

    const deleteDevMut = useMutation({
        mutationFn: deleteClientDevice,
        onSuccess: () => {
            qc.invalidateQueries({ queryKey: ['client-devices'] });
            toast.success('已删除');
        },
        onError: (e: unknown) => toast.error(e instanceof Error ? e.message : '删除失败'),
    });

    return (
        <div className="space-y-5">
            <PageHeader
                title="安卓设备"
                description="给手机 App 发一次性注册码，并管理已注册的设备。设备私钥只存在手机 Keystore 里，服务端仅保存公钥——库被拖走也冒充不了任何一台手机。"
                action={
                    <Button
                        size="sm"
                        onClick={() => setShowForm((v) => !v)}
                        className="bg-brand text-brand-fg hover:bg-brand"
                    >
                        <Plus className="size-4"/>
                        生成注册码
                    </Button>
                }
            />

            {showForm && (
                <Card className="gap-0 py-0">
                    <CardContent className="grid gap-4 py-5 sm:grid-cols-2">
                        <div className="space-y-1.5">
                            <label className="block text-xs font-semibold text-fg-2">备注</label>
                            <Input
                                value={note}
                                onChange={(e) => setNote(e.target.value)}
                                placeholder="如：13 叔的小米 13（只是给自己看的标签）"
                                className={inputClass}
                            />
                        </div>
                        <div className="flex items-end gap-2">
                            <Button
                                size="sm"
                                disabled={createMut.isPending}
                                onClick={() => createMut.mutate({ note })}
                                className="bg-brand text-brand-fg hover:bg-brand"
                            >
                                {createMut.isPending && <Loader2 className="size-3.5 animate-spin"/>}
                                {createMut.isPending ? '生成中...' : '生成'}
                            </Button>
                            <Button size="sm" variant="outline" onClick={() => setShowForm(false)}>取消</Button>
                        </div>
                    </CardContent>
                </Card>
            )}

            {issued && (
                <div className="rounded-md border border-brand/40 bg-brand-soft px-5 py-5">
                    <div className="flex items-start justify-between gap-4">
                        <div className="min-w-0">
                            <p className="text-xs font-semibold text-brand">注册码已生成 · 默认打码</p>
                            <p className="mt-2 break-all font-mono text-[19px] font-bold tracking-tight text-fg">
                                {revealed[issued.code] ? issued.code : maskCode(issued.code)}
                            </p>
                            <p className="mt-2 text-[11px] text-fg-2">
                                {remainMinutes(issued.expiresAt)} 分钟内有效、一次性。
                                直接「复制」粘到 App 的注册码输入框；需要手输再点「显示」，
                                {REVEAL_SECONDS} 秒后自动重新打码。
                            </p>
                        </div>
                        <div className="flex shrink-0 flex-col gap-2">
                            <Button
                                size="sm"
                                onClick={() => copy(issued.code, '已复制完整注册码')}
                                className="bg-brand text-brand-fg hover:bg-brand"
                            >
                                <Copy className="size-3.5"/>
                                复制
                            </Button>
                            <Button size="sm" variant="outline" onClick={() => toggleReveal(issued.code)}>
                                {revealed[issued.code] ? (
                                    <EyeOff className="size-3.5"/>
                                ) : (
                                    <Eye className="size-3.5"/>
                                )}
                                {revealed[issued.code] ? '隐藏' : '显示'}
                            </Button>
                            <Button size="sm" variant="outline" onClick={() => setIssued(null)}>
                                <X className="size-3.5"/>
                                关闭
                            </Button>
                        </div>
                    </div>
                </div>
            )}

            {/* ===== 已注册设备 ===== */}
            <section className="space-y-3">
                <div className="flex items-baseline gap-2">
                    <h2 className="text-sm font-bold text-fg">已注册设备</h2>
                    <span className="text-[11px] text-fg-3">
                        {activeDevices.length} 台可用 / 共 {devices.length} 台
                    </span>
                </div>

                {devLoading ? (
                    <div className="flex items-center justify-center rounded-md border border-line bg-surface py-14 text-sm text-fg-3">
                        <Loader2 className="mr-2 size-4 animate-spin text-brand"/>
                        正在读取设备
                    </div>
                ) : devices.length === 0 ? (
                    <div className="flex flex-col items-center rounded-md border border-line bg-surface px-6 py-14 text-center">
                        <span className="flex size-14 items-center justify-center rounded-full bg-brand-soft text-brand">
                            <Smartphone className="size-7"/>
                        </span>
                        <p className="mt-4 text-sm font-semibold text-fg-2">还没有设备注册</p>
                        <p className="mt-1 text-xs text-fg-3">
                            点右上角「生成注册码」，然后在手机 App 里注册
                        </p>
                    </div>
                ) : (
                    <div className="overflow-hidden rounded-md border border-line bg-surface">
                        {devices.map((d, i) => (
                            <DeviceRow
                                key={d.id}
                                device={d}
                                first={i === 0}
                                onRevoke={() => {
                                    if (window.confirm(`吊销 ${d.model || d.id}？该设备下次请求会被拒绝，可用新注册码重新注册。`)) {
                                        revokeDevMut.mutate(d.id);
                                    }
                                }}
                                onDelete={() => {
                                    if (window.confirm(`彻底删除 ${d.model || d.id}？删除后不留审计记录，通常只用「吊销」。`)) {
                                        deleteDevMut.mutate(d.id);
                                    }
                                }}
                            />
                        ))}
                    </div>
                )}
            </section>

            {/* ===== 待使用的注册码 =====
                只显示「现在还能用」的码：一次性、5 分钟后过期，用完或过期就自动从
                这里消失。早先列的是「最近 50 条」含已用/已过期，页面上留着一堆废码
                只是噪音——它们既不能再注册，也无法撤回。一条可用都没有时整块不渲染。 */}
            {pendingCodes.length > 0 && (
                <section className="space-y-3">
                    <div className="flex items-baseline gap-2">
                        <h2 className="text-sm font-bold text-fg">待使用的注册码</h2>
                        <span className="text-[11px] text-fg-3">
                            {pendingCodes.length} 张 · 用过或过期即从列表消失
                        </span>
                    </div>
                    <div className="overflow-hidden rounded-md border border-line bg-surface">
                        {pendingCodes.map((c, i) => (
                            <div
                                key={c.code}
                                className={cn(
                                    'flex flex-wrap items-center gap-3 px-5 py-3.5',
                                    i > 0 && 'border-t border-line-soft',
                                )}
                            >
                                <div className="min-w-[240px] flex-1">
                                    <span className="font-mono text-[13px] font-semibold text-fg">
                                        {revealed[c.code] ? c.code : maskCode(c.code)}
                                    </span>
                                    <div className="mt-1 text-[11px] text-fg-3">
                                        {c.note || '无备注'} · {fmtTime(c.createdAt)} 生成 · 还剩{' '}
                                        {remainMinutes(c.expiresAt)} 分钟
                                    </div>
                                </div>
                                <Button
                                    size="sm"
                                    variant="outline"
                                    onClick={() => copy(c.code, '已复制完整注册码')}
                                >
                                    <Copy className="size-3.5"/>
                                    复制
                                </Button>
                                <Button
                                    size="sm"
                                    variant="outline"
                                    onClick={() => toggleReveal(c.code)}
                                >
                                    {revealed[c.code] ? (
                                        <EyeOff className="size-3.5"/>
                                    ) : (
                                        <Eye className="size-3.5"/>
                                    )}
                                    {revealed[c.code] ? '隐藏' : '显示'}
                                </Button>
                                <Button
                                    size="sm"
                                    variant="outline"
                                    onClick={() => revokeCodeMut.mutate(c.code)}
                                >
                                    <Ban className="size-3.5"/>
                                    撤回
                                </Button>
                            </div>
                        ))}
                    </div>
                </section>
            )}

            <div className="flex items-start gap-2 rounded-md border border-line bg-surface-2 px-4 py-3 text-[11px] leading-5 text-fg-3">
                <ShieldCheck className="mt-0.5 size-4 shrink-0 text-ok"/>
                <p>
                    注册码只是准入门槛，不是凭证：设备用它换到身份后，之后每次请求都用自己 Keystore
                    里的私钥签名（ECDSA P-256），服务端验签。所以注册码过期、被撤回都不影响已注册的设备；
                    反过来，吊销设备也不需要回收任何密钥，直接把客户端拽回注册页。
                </p>
            </div>
        </div>
    );
}

function DeviceRow({
    device,
    first,
    onRevoke,
    onDelete,
}: {
    device: ClientDevice;
    first: boolean;
    onRevoke: () => void;
    onDelete: () => void;
}) {
    const active = device.status === 'active';
    return (
        <div className={cn('flex flex-wrap items-center gap-3 px-5 py-4', !first && 'border-t border-line-soft')}>
            <div className="min-w-[260px] flex-1">
                <div className="flex flex-wrap items-center gap-2">
                    <span className="text-sm font-bold text-fg">{device.model || '未知机型'}</span>
                    <span
                        className={cn(
                            'rounded-full border px-2 py-0.5 text-[10px] font-semibold',
                            active ? 'border-ok/30 bg-ok/10 text-ok' : 'border-err/30 bg-err/10 text-err',
                        )}
                    >
                        {active ? '可用' : '已吊销'}
                    </span>
                    <span className="text-[11px] text-fg-3">
                        Android {device.osVersion || '?'} · App {device.appVersion || '?'}
                    </span>
                </div>
                {/* 设备标识只做「认得出是哪台」+ 可复制。完整 UUID 平铺会把这一行撑成两行，
                    而且 dev_ 前缀容易被当成 AccessKey 之类的凭据——这里明确标一句「设备标识」。 */}
                <div className="mt-1 flex flex-wrap items-center gap-1.5">
                    <button
                        type="button"
                        onClick={() => copy(device.id)}
                        title={`设备标识，不是凭据。完整值：${device.id}（点击复制）`}
                        className="group flex items-center gap-1 font-mono text-[11px] text-fg-2 transition-colors hover:text-brand"
                    >
                        {shortId(device.id)}
                        <Copy className="size-3 shrink-0 opacity-0 transition-opacity group-hover:opacity-100"/>
                    </button>
                    <span className="rounded border border-line-soft px-1.5 py-px text-[10px] text-fg-3">
                        设备标识
                    </span>
                </div>
                <div className="mt-1 text-[11px] text-fg-3">
                    账号 {device.username || '—'}
                    {' · '}
                    {device.lastSeenAt ? `最后活跃 ${fmtTime(device.lastSeenAt)}` : '从未验签'}
                    {device.lastIp ? ` · ${device.lastIp}` : ''}
                </div>
            </div>

            <div className="flex items-center gap-2">
                {active ? (
                    <Button size="sm" variant="outline" onClick={onRevoke}>
                        <Ban className="size-3.5"/>
                        吊销
                    </Button>
                ) : (
                    <span className="flex items-center gap-1 text-[11px] text-fg-3">
                        <Check className="size-3.5 text-ok"/>
                        已拦在验签层
                    </span>
                )}
                <Button
                    size="sm"
                    variant="outline"
                    onClick={onDelete}
                    className="text-err hover:text-err"
                >
                    <Trash2 className="size-3.5"/>
                    删除
                </Button>
            </div>
        </div>
    );
}
