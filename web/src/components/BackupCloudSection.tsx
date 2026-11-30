import {useEffect, useState} from 'react';
import {useMutation, useQuery, useQueryClient} from '@tanstack/react-query';
import {toast} from 'sonner';
import {
    CloudUpload,
    Loader2,
    Play,
    Plus,
    RefreshCw,
    Save,
    Trash2,
    Download,
    ArchiveRestore,
    CircleCheck,
    CircleAlert,
} from 'lucide-react';
import {Card, CardContent, CardDescription, CardHeader, CardTitle} from '@/components/ui/card';
import {Button} from '@/components/ui/button';
import {Input} from '@/components/ui/input';
import {Switch} from '@/components/ui/switch';
import {
    Dialog,
    DialogContent,
    DialogDescription,
    DialogFooter,
    DialogHeader,
    DialogTitle,
} from '@/components/ui/dialog';
import {
    deleteRemoteBackup,
    downloadRemoteBackup,
    getBackupRuns,
    getBackupSchedule,
    listRemoteBackups,
    restoreRemoteBackup,
    runBackupNow,
    saveBackupSchedule,
    testBackupTarget,
    type BackupRunRecord,
    type BackupScheduleConfig,
    type BackupTarget,
    type RemoteObject,
    type RemoteType,
} from '@/api/backup';

const CRON_PRESETS = [
    {label: '每天 03:00', value: '0 3 * * *'},
    {label: '每天 00:00 与 12:00', value: '0 0,12 * * *'},
    {label: '每 6 小时', value: '0 */6 * * *'},
    {label: '每 12 小时', value: '0 */12 * * *'},
    {label: '每周日 03:00', value: '0 3 * * 0'},
    {label: '每月 1 日 03:00', value: '0 3 1 * *'},
];

function formatBytes(bytes?: number): string {
    if (!bytes) {
        return '0 B';
    }
    const units = ['B', 'KB', 'MB', 'GB'];
    const index = Math.min(Math.floor(Math.log(bytes) / Math.log(1024)), units.length - 1);
    const value = bytes / 1024 ** index;
    return `${value.toFixed(index === 0 ? 0 : 1)} ${units[index]}`;
}

function formatTime(timestamp?: number): string {
    if (!timestamp) {
        return '—';
    }
    const date = new Date(timestamp);
    const pad = (value: number) => String(value).padStart(2, '0');
    return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

const emptyTarget = (type: RemoteType): BackupTarget => ({
    id: '',
    name: '',
    type,
    enabled: true,
    endpoint: '',
    region: '',
    bucket: '',
    prefix: 'sms-backup',
    accessKey: '',
    secretKey: '',
    useSsl: true,
    pathStyle: false,
    url: '',
    username: '',
    password: '',
});

export function BackupCloudSection({passwordEnabled}: {passwordEnabled: boolean}) {
    const queryClient = useQueryClient();

    const scheduleQuery = useQuery({queryKey: ['backupSchedule'], queryFn: getBackupSchedule});
    const runsQuery = useQuery({queryKey: ['backupRuns'], queryFn: getBackupRuns});

    const [config, setConfig] = useState<BackupScheduleConfig | null>(null);
    const [dirty, setDirty] = useState(false);

    useEffect(() => {
        if (scheduleQuery.data && !dirty) {
            setConfig(scheduleQuery.data);
        }
    }, [scheduleQuery.data, dirty]);

    const patch = (updater: (prev: BackupScheduleConfig) => BackupScheduleConfig) => {
        setConfig((prev) => (prev ? updater(prev) : prev));
        setDirty(true);
    };

    const saveMutation = useMutation({
        mutationFn: (payload: BackupScheduleConfig) => saveBackupSchedule(payload),
        onSuccess: async () => {
            setDirty(false);
            toast.success('定时备份配置已保存');
            await queryClient.invalidateQueries({queryKey: ['backupSchedule']});
        },
        onError: (error: unknown) => {
            toast.error(error instanceof Error ? error.message : '保存失败');
        },
    });

    const runMutation = useMutation({
        mutationFn: runBackupNow,
        onSuccess: async (record) => {
            if (record.success) {
                toast.success(`备份完成：${record.fileName}`);
            } else {
                const failed = record.targets.filter((item) => !item.success).map((item) => item.targetName);
                toast.warning(`备份已生成，但以下目标上传失败：${failed.join('、')}`);
            }
            await queryClient.invalidateQueries({queryKey: ['backupRuns']});
        },
        onError: (error: unknown) => {
            toast.error(error instanceof Error ? error.message : '备份执行失败');
        },
    });

    // ---- 存储目标编辑 ----
    const [editing, setEditing] = useState<BackupTarget | null>(null);
    const [testing, setTesting] = useState(false);

    const openNewTarget = () => setEditing(emptyTarget('s3'));
    const openEditTarget = (target: BackupTarget) => setEditing({...target});

    const upsertTarget = (target: BackupTarget) => {
        patch((prev) => {
            const exists = prev.targets.some((item) => item.id === target.id);
            const targets = exists
                ? prev.targets.map((item) => (item.id === target.id ? target : item))
                : [...prev.targets, target];
            return {...prev, targets};
        });
    };

    const removeTarget = (id: string) => {
        patch((prev) => ({...prev, targets: prev.targets.filter((item) => item.id !== id)}));
    };

    const toggleTarget = (id: string, enabled: boolean) => {
        patch((prev) => ({
            ...prev,
            targets: prev.targets.map((item) => (item.id === id ? {...item, enabled} : item)),
        }));
    };

    const handleTest = async () => {
        if (!editing) {
            return;
        }
        setTesting(true);
        try {
            await testBackupTarget(editing);
            toast.success('连接成功');
        } catch (error) {
            toast.error(error instanceof Error ? error.message : '连接失败');
        } finally {
            setTesting(false);
        }
    };

    // ---- 远端备份浏览 ----
    const [remoteTarget, setRemoteTarget] = useState<BackupTarget | null>(null);
    const [remoteItems, setRemoteItems] = useState<RemoteObject[]>([]);
    const [remoteLoading, setRemoteLoading] = useState(false);

    const loadRemote = async (target: BackupTarget) => {
        setRemoteLoading(true);
        try {
            const data = await listRemoteBackups(target.id);
            setRemoteItems(data.items);
        } catch (error) {
            setRemoteItems([]);
            toast.error(error instanceof Error ? error.message : '读取远端备份失败');
        } finally {
            setRemoteLoading(false);
        }
    };

    const openRemote = (target: BackupTarget) => {
        setRemoteTarget(target);
        void loadRemote(target);
    };

    const handleDeleteRemote = async (name: string) => {
        if (!remoteTarget) {
            return;
        }
        try {
            await deleteRemoteBackup(remoteTarget.id, name);
            toast.success('已删除');
            await loadRemote(remoteTarget);
        } catch (error) {
            toast.error(error instanceof Error ? error.message : '删除失败');
        }
    };

    const handleDownloadRemote = async (name: string) => {
        if (!remoteTarget) {
            return;
        }
        try {
            await downloadRemoteBackup(remoteTarget.id, name);
        } catch (error) {
            toast.error(error instanceof Error ? error.message : '下载失败');
        }
    };

    // ---- 从远端恢复 ----
    const [restoreTarget, setRestoreTarget] = useState<{targetId: string; name: string} | null>(null);
    const [restorePassword, setRestorePassword] = useState('');
    const [restoreDatabase, setRestoreDatabase] = useState(true);
    const [restoreConfig, setRestoreConfig] = useState(false);

    const restoreMutation = useMutation({
        mutationFn: () => {
            if (!restoreTarget) {
                throw new Error('缺少恢复目标');
            }
            return restoreRemoteBackup({
                targetId: restoreTarget.targetId,
                name: restoreTarget.name,
                password: restorePassword,
                restoreDatabase,
                restoreConfig,
            });
        },
        onSuccess: async (result) => {
            setRestoreTarget(null);
            setRestorePassword('');
            toast.success(`恢复完成，共 ${Object.values(result.tables).reduce((a, b) => a + b, 0)} 行数据`);
            await queryClient.invalidateQueries({queryKey: ['backupHistory']});
            await queryClient.invalidateQueries({queryKey: ['backupRuns']});
        },
        onError: (error: unknown) => {
            toast.error(error instanceof Error ? error.message : '恢复失败');
        },
    });

    const runs = runsQuery.data?.items ?? [];

    return (
        <div className="space-y-4">
            <Card>
                <CardHeader>
                    <CardTitle className="flex items-center gap-2">
                        <CloudUpload className="size-4"/> 定时备份
                    </CardTitle>
                    <CardDescription>
                        按计划生成备份包并上传到对象存储（S3 兼容）或 WebDAV。一次导出、多处上传，每个目标各自保留最近 N 份。
                    </CardDescription>
                </CardHeader>
                <CardContent className="space-y-4">
                    {!config ? (
                        <div className="text-sm text-fg-3">加载中…</div>
                    ) : (
                        <>
                            <div className="flex items-center justify-between rounded-lg border border-border p-3">
                                <div>
                                    <div className="text-sm font-medium">启用定时备份</div>
                                    <div className="text-xs text-fg-3">关闭后不再自动执行，手动「立即备份」仍可用</div>
                                </div>
                                <Switch
                                    checked={config.enabled}
                                    onCheckedChange={(checked) => patch((prev) => ({...prev, enabled: checked}))}
                                />
                            </div>

                            <div className="grid gap-3 sm:grid-cols-2">
                                <label className="space-y-1.5">
                                    <span className="text-xs text-fg-3">执行计划</span>
                                    <select
                                        className="h-9 w-full rounded-md border border-input bg-transparent px-3 text-sm"
                                        value={CRON_PRESETS.some((item) => item.value === config.cron) ? config.cron : 'custom'}
                                        onChange={(event) => {
                                            const value = event.target.value;
                                            if (value === 'custom') {
                                                return;
                                            }
                                            patch((prev) => ({...prev, cron: value}));
                                        }}
                                    >
                                        {CRON_PRESETS.map((item) => (
                                            <option key={item.value} value={item.value}>{item.label}</option>
                                        ))}
                                        <option value="custom">自定义表达式</option>
                                    </select>
                                    <Input
                                        value={config.cron}
                                        onChange={(event) => patch((prev) => ({...prev, cron: event.target.value}))}
                                        placeholder="0 3 * * *"
                                        className="font-mono text-xs"
                                    />
                                    <span className="text-[11px] text-fg-3">标准 5 段 cron：分 时 日 月 周</span>
                                </label>

                                <label className="space-y-1.5">
                                    <span className="text-xs text-fg-3">每个目标保留份数</span>
                                    <Input
                                        type="number"
                                        min={1}
                                        max={365}
                                        value={config.keep}
                                        onChange={(event) =>
                                            patch((prev) => ({...prev, keep: Number(event.target.value) || 1}))
                                        }
                                    />
                                    <span className="text-[11px] text-fg-3">超出后自动删除最旧的备份</span>
                                </label>
                            </div>

                            <div className="flex items-center justify-between rounded-lg border border-border p-3">
                                <div>
                                    <div className="text-sm font-medium">备份包含配置文件</div>
                                    <div className="text-xs text-fg-3">含用户密码哈希、OIDC 密钥，请确认远端存储可信</div>
                                </div>
                                <Switch
                                    checked={config.includeConfig}
                                    onCheckedChange={(checked) => patch((prev) => ({...prev, includeConfig: checked}))}
                                />
                            </div>

                            <div className="flex flex-wrap gap-2">
                                <Button
                                    onClick={() => saveMutation.mutate(config)}
                                    disabled={saveMutation.isPending || !dirty}
                                >
                                    {saveMutation.isPending ? <Loader2 className="size-4 animate-spin"/> :
                                        <Save className="size-4"/>} 保存配置
                                </Button>
                                <Button
                                    variant="outline"
                                    onClick={() => runMutation.mutate()}
                                    disabled={runMutation.isPending || config.targets.filter((item) => item.enabled).length === 0}
                                >
                                    {runMutation.isPending ? <Loader2 className="size-4 animate-spin"/> :
                                        <Play className="size-4"/>} 立即备份
                                </Button>
                                {dirty && <span className="self-center text-xs text-amber-500">有未保存的修改</span>}
                            </div>
                        </>
                    )}
                </CardContent>
            </Card>

            <Card>
                <CardHeader className="flex-row items-start justify-between gap-3">
                    <div>
                        <CardTitle>存储目标</CardTitle>
                        <CardDescription>支持 S3 兼容对象存储（MinIO / 阿里云 OSS / 腾讯云 COS / R2）与 WebDAV</CardDescription>
                    </div>
                    <Button size="sm" variant="outline" onClick={openNewTarget}>
                        <Plus className="size-4"/> 添加目标
                    </Button>
                </CardHeader>
                <CardContent>
                    {!config || config.targets.length === 0 ? (
                        <div className="rounded-lg border border-dashed border-border p-6 text-center text-sm text-fg-3">
                            还没有存储目标。添加一个之后，定时备份才会真正把文件传出去。
                        </div>
                    ) : (
                        <div className="space-y-2">
                            {config.targets.map((target) => (
                                <div key={target.id || target.name}
                                     className="flex flex-wrap items-center gap-3 rounded-lg border border-border p-3">
                                    <div className="min-w-0 flex-1">
                                        <div className="flex items-center gap-2 text-sm font-medium">
                                            {target.name || '(未命名)'}
                                            <span className="rounded bg-surface-2 px-1.5 py-0.5 text-[11px] uppercase text-fg-3">
                                                {target.type}
                                            </span>
                                        </div>
                                        <div className="truncate text-xs text-fg-3">
                                            {target.type === 's3'
                                                ? `${target.endpoint || '—'} / ${target.bucket || '—'}${target.prefix ? ' / ' + target.prefix : ''}`
                                                : `${target.url || '—'}${target.prefix ? ' / ' + target.prefix : ''}`}
                                        </div>
                                    </div>
                                    <Switch
                                        checked={target.enabled}
                                        onCheckedChange={(checked) => toggleTarget(target.id, checked)}
                                    />
                                    <Button size="sm" variant="ghost" onClick={() => openRemote(target)}>
                                        <RefreshCw className="size-4"/> 远端备份
                                    </Button>
                                    <Button size="sm" variant="ghost" onClick={() => openEditTarget(target)}>
                                        编辑
                                    </Button>
                                    <Button
                                        size="sm"
                                        variant="ghost"
                                        className="text-red-500"
                                        onClick={() => removeTarget(target.id)}
                                    >
                                        <Trash2 className="size-4"/>
                                    </Button>
                                </div>
                            ))}
                        </div>
                    )}
                </CardContent>
            </Card>

            <Card>
                <CardHeader>
                    <CardTitle>执行记录</CardTitle>
                    <CardDescription>最近 {runs.length} 次定时 / 手动备份的结果</CardDescription>
                </CardHeader>
                <CardContent>
                    {runs.length === 0 ? (
                        <div className="text-sm text-fg-3">还没有执行过备份</div>
                    ) : (
                        <div className="space-y-2">
                            {runs.map((record) => (
                                <RunRow key={record.id} record={record}/>
                            ))}
                        </div>
                    )}
                </CardContent>
            </Card>

            {/* 目标编辑弹窗 */}
            <Dialog open={!!editing} onOpenChange={(open) => !open && setEditing(null)}>
                <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-lg">
                    <DialogHeader>
                        <DialogTitle>{editing?.id ? '编辑存储目标' : '添加存储目标'}</DialogTitle>
                        <DialogDescription>密钥会加密保存在数据库里，留空表示沿用已保存的值</DialogDescription>
                    </DialogHeader>

                    {editing && (
                        <div className="space-y-3">
                            <div className="grid grid-cols-2 gap-2">
                                {(['s3', 'webdav'] as RemoteType[]).map((type) => (
                                    <Button
                                        key={type}
                                        type="button"
                                        variant={editing.type === type ? 'default' : 'outline'}
                                        onClick={() => setEditing({...editing, type})}
                                    >
                                        {type === 's3' ? 'S3 兼容' : 'WebDAV'}
                                    </Button>
                                ))}
                            </div>

                            <Field label="名称">
                                <Input
                                    value={editing.name}
                                    onChange={(event) => setEditing({...editing, name: event.target.value})}
                                    placeholder={editing.type === 's3' ? '阿里云 OSS' : '群晖 WebDAV'}
                                />
                            </Field>

                            {editing.type === 's3' ? (
                                <>
                                    <Field label="Endpoint">
                                        <Input
                                            value={editing.endpoint ?? ''}
                                            onChange={(event) => setEditing({...editing, endpoint: event.target.value})}
                                            placeholder="s3.example.com 或 https://oss-cn-hangzhou.aliyuncs.com"
                                        />
                                    </Field>
                                    <div className="grid grid-cols-2 gap-2">
                                        <Field label="Bucket">
                                            <Input
                                                value={editing.bucket ?? ''}
                                                onChange={(event) => setEditing({...editing, bucket: event.target.value})}
                                                placeholder="sms-backup"
                                            />
                                        </Field>
                                        <Field label="Region（可空）">
                                            <Input
                                                value={editing.region ?? ''}
                                                onChange={(event) => setEditing({...editing, region: event.target.value})}
                                                placeholder="us-east-1"
                                            />
                                        </Field>
                                    </div>
                                    <Field label="AccessKey">
                                        <Input
                                            value={editing.accessKey ?? ''}
                                            onChange={(event) => setEditing({...editing, accessKey: event.target.value})}
                                            placeholder="AK"
                                        />
                                    </Field>
                                    <Field label={editing.hasSecret ? 'SecretKey（已保存，留空不修改）' : 'SecretKey'}>
                                        <Input
                                            type="password"
                                            value={editing.secretKey ?? ''}
                                            onChange={(event) => setEditing({...editing, secretKey: event.target.value})}
                                            placeholder={editing.hasSecret ? '••••••••' : 'SK'}
                                        />
                                    </Field>
                                    <div className="flex items-center justify-between rounded-md border border-border p-2">
                                        <span className="text-xs">使用 HTTPS</span>
                                        <Switch
                                            checked={editing.useSsl ?? true}
                                            onCheckedChange={(checked) => setEditing({...editing, useSsl: checked})}
                                        />
                                    </div>
                                    <div className="flex items-center justify-between rounded-md border border-border p-2">
                                        <div>
                                            <div className="text-xs">Path-Style 访问</div>
                                            <div className="text-[11px] text-fg-3">MinIO、自建网关一般需要开启</div>
                                        </div>
                                        <Switch
                                            checked={editing.pathStyle ?? false}
                                            onCheckedChange={(checked) => setEditing({...editing, pathStyle: checked})}
                                        />
                                    </div>
                                </>
                            ) : (
                                <>
                                    <Field label="WebDAV 地址">
                                        <Input
                                            value={editing.url ?? ''}
                                            onChange={(event) => setEditing({...editing, url: event.target.value})}
                                            placeholder="https://dav.example.com/remote.php/dav/files/user"
                                        />
                                    </Field>
                                    <div className="grid grid-cols-2 gap-2">
                                        <Field label="用户名">
                                            <Input
                                                value={editing.username ?? ''}
                                                onChange={(event) => setEditing({...editing, username: event.target.value})}
                                            />
                                        </Field>
                                        <Field label={editing.hasSecret ? '密码（已保存）' : '密码'}>
                                            <Input
                                                type="password"
                                                value={editing.password ?? ''}
                                                onChange={(event) => setEditing({...editing, password: event.target.value})}
                                                placeholder={editing.hasSecret ? '••••••••' : ''}
                                            />
                                        </Field>
                                    </div>
                                </>
                            )}

                            <Field label="目录 / 前缀（可空）">
                                <Input
                                    value={editing.prefix ?? ''}
                                    onChange={(event) => setEditing({...editing, prefix: event.target.value})}
                                    placeholder="sms-backup"
                                />
                            </Field>
                        </div>
                    )}

                    <DialogFooter className="gap-2">
                        <Button variant="outline" onClick={handleTest} disabled={testing}>
                            {testing ? <Loader2 className="size-4 animate-spin"/> : null} 测试连接
                        </Button>
                        <Button
                            onClick={() => {
                                if (editing) {
                                    upsertTarget(editing);
                                    setEditing(null);
                                    toast.info('已加入列表，记得点「保存配置」');
                                }
                            }}
                        >
                            确定
                        </Button>
                    </DialogFooter>
                </DialogContent>
            </Dialog>

            {/* 远端备份列表 */}
            <Dialog open={!!remoteTarget} onOpenChange={(open) => !open && setRemoteTarget(null)}>
                <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-2xl">
                    <DialogHeader>
                        <DialogTitle>{remoteTarget?.name} 的远端备份</DialogTitle>
                        <DialogDescription>
                            {remoteLoading ? '读取中…' : `共 ${remoteItems.length} 份，可直接下载或恢复`}
                        </DialogDescription>
                    </DialogHeader>

                    <div className="space-y-2">
                        {remoteLoading ? (
                            <div className="flex items-center gap-2 text-sm text-fg-3">
                                <Loader2 className="size-4 animate-spin"/> 读取中…
                            </div>
                        ) : remoteItems.length === 0 ? (
                            <div className="text-sm text-fg-3">远端还没有备份文件</div>
                        ) : (
                            remoteItems.map((item) => (
                                <div key={item.name}
                                     className="flex flex-wrap items-center gap-2 rounded-lg border border-border p-2">
                                    <div className="min-w-0 flex-1">
                                        <div className="truncate text-xs font-medium">{item.name}</div>
                                        <div className="text-[11px] text-fg-3">
                                            {formatBytes(item.size)} · {formatTime(item.lastModified)}
                                        </div>
                                    </div>
                                    <Button size="sm" variant="ghost" onClick={() => handleDownloadRemote(item.name)}>
                                        <Download className="size-4"/>
                                    </Button>
                                    <Button
                                        size="sm"
                                        variant="ghost"
                                        onClick={() => {
                                            setRestoreTarget({targetId: remoteTarget!.id, name: item.name});
                                            setRestorePassword('');
                                            setRestoreDatabase(true);
                                            setRestoreConfig(false);
                                        }}
                                    >
                                        <ArchiveRestore className="size-4"/> 恢复
                                    </Button>
                                    <Button
                                        size="sm"
                                        variant="ghost"
                                        className="text-red-500"
                                        onClick={() => handleDeleteRemote(item.name)}
                                    >
                                        <Trash2 className="size-4"/>
                                    </Button>
                                </div>
                            ))
                        )}
                    </div>
                </DialogContent>
            </Dialog>

            {/* 远端恢复确认 */}
            <Dialog open={!!restoreTarget} onOpenChange={(open) => !open && setRestoreTarget(null)}>
                <DialogContent className="sm:max-w-md">
                    <DialogHeader>
                        <DialogTitle>从远端备份恢复</DialogTitle>
                        <DialogDescription className="break-all">{restoreTarget?.name}</DialogDescription>
                    </DialogHeader>

                    <div className="space-y-3">
                        <div className="rounded-md border border-amber-500/40 bg-amber-500/10 p-2 text-xs text-amber-600">
                            恢复会覆盖当前数据库中的对应表，操作前会自动生成一份 pre-restore 备份。
                        </div>
                        <div className="flex items-center justify-between rounded-md border border-border p-2">
                            <span className="text-xs">恢复数据库</span>
                            <Switch checked={restoreDatabase} onCheckedChange={setRestoreDatabase}/>
                        </div>
                        <div className="flex items-center justify-between rounded-md border border-border p-2">
                            <span className="text-xs">恢复配置文件（App 段）</span>
                            <Switch checked={restoreConfig} onCheckedChange={setRestoreConfig}/>
                        </div>
                        {passwordEnabled && (
                            <Field label="当前账号密码">
                                <Input
                                    type="password"
                                    value={restorePassword}
                                    onChange={(event) => setRestorePassword(event.target.value)}
                                    placeholder="确认恢复需要输入密码"
                                />
                            </Field>
                        )}
                    </div>

                    <DialogFooter>
                        <Button
                            variant="outline"
                            onClick={() => setRestoreTarget(null)}
                        >
                            取消
                        </Button>
                        <Button
                            onClick={() => restoreMutation.mutate()}
                            disabled={restoreMutation.isPending || (passwordEnabled && !restorePassword)}
                        >
                            {restoreMutation.isPending ? <Loader2 className="size-4 animate-spin"/> : null} 确认恢复
                        </Button>
                    </DialogFooter>
                </DialogContent>
            </Dialog>
        </div>
    );
}

function Field({label, children}: {label: string; children: React.ReactNode}) {
    return (
        <label className="block space-y-1.5">
            <span className="text-xs text-fg-3">{label}</span>
            {children}
        </label>
    );
}

function RunRow({record}: {record: BackupRunRecord}) {
    const [open, setOpen] = useState(false);
    return (
        <div className="rounded-lg border border-border p-2">
            <button
                type="button"
                className="flex w-full flex-wrap items-center gap-2 text-left"
                onClick={() => setOpen((prev) => !prev)}
            >
                {record.success ? (
                    <CircleCheck className="size-4 text-emerald-500"/>
                ) : (
                    <CircleAlert className="size-4 text-amber-500"/>
                )}
                <span className="text-xs font-medium">{formatTime(record.at)}</span>
                <span className="rounded bg-surface-2 px-1.5 py-0.5 text-[11px] text-fg-3">
                    {record.trigger === 'schedule' ? '定时' : '手动'}
                </span>
                <span className="min-w-0 flex-1 truncate text-xs text-fg-3">{record.fileName}</span>
                <span className="text-[11px] text-fg-3">{formatBytes(record.size)}</span>
            </button>
            {open && (
                <div className="mt-2 space-y-1 border-t border-border pt-2">
                    {record.targets.map((target) => (
                        <div key={target.targetId} className="flex items-start gap-2 text-[11px]">
                            {target.success ? (
                                <CircleCheck className="mt-0.5 size-3 text-emerald-500"/>
                            ) : (
                                <CircleAlert className="mt-0.5 size-3 text-red-500"/>
                            )}
                            <span className="font-medium">{target.targetName}</span>
                            <span className="min-w-0 flex-1 break-all text-fg-3">
                                {target.success ? target.objectName : target.error}
                            </span>
                        </div>
                    ))}
                    {record.error && <div className="text-[11px] text-red-500">{record.error}</div>}
                </div>
            )}
        </div>
    );
}
