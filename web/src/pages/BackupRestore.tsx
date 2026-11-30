import {useRef, useState} from 'react';
import {
    ArchiveRestore,
    CheckCircle2,
    Database,
    Download,
    FileArchive,
    HardDriveDownload,
    Loader2,
    ShieldAlert,
    TriangleAlert,
    Upload,
} from 'lucide-react';
import {useMutation, useQuery, useQueryClient} from '@tanstack/react-query';
import {toast} from 'sonner';
import {PageHeader} from '@/components/PageHeader';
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
import {getAuthConfig} from '@/api/auth';
import {BackupCloudSection} from '@/components/BackupCloudSection';
import {
    downloadBackup,
    downloadHistoryBackup,
    getBackupHistory,
    inspectBackup,
    restoreBackup,
    type BackupInspect,
    type RestoreResult,
} from '@/api/backup';

const TABLE_LABELS: Record<string, string> = {
    properties: '系统配置',
    text_messages: '短信记录',
    scheduled_tasks: '计划任务',
};

function tableLabel(name: string): string {
    return TABLE_LABELS[name] ?? name;
}

function formatBytes(bytes: number): string {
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
    return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}

export default function BackupRestore() {
    const queryClient = useQueryClient();
    const fileInputRef = useRef<HTMLInputElement>(null);

    const [includeConfig, setIncludeConfig] = useState(true);
    const [note, setNote] = useState('');
    const [selectedFile, setSelectedFile] = useState<File | null>(null);
    const [inspect, setInspect] = useState<BackupInspect | null>(null);
    const [restoreDatabase, setRestoreDatabase] = useState(true);
    const [restoreConfig, setRestoreConfig] = useState(false);
    const [password, setPassword] = useState('');
    const [confirmOpen, setConfirmOpen] = useState(false);
    const [result, setResult] = useState<RestoreResult | null>(null);

    const authConfigQuery = useQuery({
        queryKey: ['authConfig'],
        queryFn: getAuthConfig,
        staleTime: 5 * 60 * 1000,
    });
    const passwordEnabled = authConfigQuery.data?.passwordEnabled ?? true;

    const historyQuery = useQuery({
        queryKey: ['backupHistory'],
        queryFn: getBackupHistory,
    });

    const exportMutation = useMutation({
        mutationFn: () => downloadBackup(includeConfig, note.trim()),
        onSuccess: (fileName) => {
            toast.success(`备份已下载：${fileName}`);
            setNote('');
        },
        onError: (error: unknown) => {
            toast.error(error instanceof Error ? error.message : '导出备份失败');
        },
    });

    const inspectMutation = useMutation({
        mutationFn: (file: File) => inspectBackup(file),
        onSuccess: (data) => {
            setInspect(data);
            setResult(null);
            setRestoreDatabase(data.restorableTables.length > 0);
            setRestoreConfig(false);
        },
        onError: (error: unknown) => {
            setInspect(null);
            setSelectedFile(null);
            if (fileInputRef.current) {
                fileInputRef.current.value = '';
            }
            toast.error(error instanceof Error ? error.message : '备份文件校验失败');
        },
    });

    const restoreMutation = useMutation({
        mutationFn: () => {
            if (!selectedFile) {
                throw new Error('请先选择备份文件');
            }
            return restoreBackup(selectedFile, {password, restoreDatabase, restoreConfig});
        },
        onSuccess: async (data) => {
            setConfirmOpen(false);
            setResult(data);
            // 数据已经变化，之前的预检结果不再准确
            setInspect(null);
            setPassword('');
            toast.success('恢复完成');
            await queryClient.invalidateQueries({queryKey: ['backupHistory']});
            await queryClient.invalidateQueries({queryKey: ['deviceStatus']});
        },
        onError: (error: unknown) => {
            setConfirmOpen(false);
            toast.error(error instanceof Error ? error.message : '恢复失败');
        },
    });

    const handleSelectFile = (file: File | null) => {
        if (!file) {
            return;
        }
        if (!file.name.toLowerCase().endsWith('.zip')) {
            toast.warning('请选择本系统导出的 .zip 备份文件');
            return;
        }
        setSelectedFile(file);
        setInspect(null);
        setResult(null);
        setPassword('');
        inspectMutation.mutate(file);
    };

    const canRestore = Boolean(inspect)
        && (restoreDatabase || restoreConfig)
        && (!passwordEnabled || password.length > 0)
        && !restoreMutation.isPending;

    return (
        <div className="space-y-6 animate-in fade-in duration-300">
            <PageHeader
                title="备份与恢复"
                description="导出整套数据做离线留存，或从备份包恢复系统配置、短信记录与计划任务。"
            />

            <div className="flex items-start gap-3 rounded-2xl border border-amber-200 bg-amber-50 px-5 py-4 text-sm text-amber-900">
                <ShieldAlert className="mt-0.5 size-5 shrink-0"/>
                <div className="space-y-1">
                    <p className="font-medium">备份文件包含敏感信息</p>
                    <p className="text-amber-800/90">
                        包含数据库（短信内容、号码）以及 config.yaml 中的账号密码哈希、JWT 密钥、OIDC 与通知渠道密钥。
                        请存放在可信位置，不要通过公开渠道传输。
                    </p>
                </div>
            </div>

            <div className="grid grid-cols-1 gap-6 xl:grid-cols-2">
                <Card>
                    <CardHeader>
                        <CardTitle className="flex items-center gap-2 text-base">
                            <HardDriveDownload className="size-5 text-blue-600"/>
                            导出备份
                        </CardTitle>
                        <CardDescription>
                            导出时会对数据库做一致性快照，服务无需停机。
                        </CardDescription>
                    </CardHeader>
                    <CardContent className="space-y-5">
                        <div className="flex items-center justify-between gap-4 rounded-xl border border-slate-200 bg-slate-50 p-4">
                            <div>
                                <div className="font-medium text-gray-900">包含配置文件</div>
                                <div className="mt-1 text-sm text-gray-500">
                                    一并打包 config.yaml（账号、JWT、串口、OIDC）
                                </div>
                            </div>
                            <Switch
                                checked={includeConfig}
                                onCheckedChange={setIncludeConfig}
                                aria-label="包含配置文件"
                            />
                        </div>

                        <div className="space-y-2">
                            <label htmlFor="backup-note" className="block text-sm font-medium text-gray-800">
                                备注（可选）
                            </label>
                            <Input
                                id="backup-note"
                                value={note}
                                maxLength={100}
                                placeholder="例如：升级前备份"
                                onChange={(event) => setNote(event.target.value)}
                            />
                        </div>

                        <div className="flex justify-end border-t border-gray-100 pt-5">
                            <Button
                                onClick={() => exportMutation.mutate()}
                                disabled={exportMutation.isPending}
                            >
                                {exportMutation.isPending
                                    ? <Loader2 className="size-4 animate-spin"/>
                                    : <Download className="size-4"/>}
                                导出并下载
                            </Button>
                        </div>
                    </CardContent>
                </Card>

                <Card>
                    <CardHeader>
                        <CardTitle className="flex items-center gap-2 text-base">
                            <ArchiveRestore className="size-5 text-blue-600"/>
                            从备份恢复
                        </CardTitle>
                        <CardDescription>
                            恢复前会自动在服务器上留一份当前数据备份，可随时下载回滚。
                        </CardDescription>
                    </CardHeader>
                    <CardContent className="space-y-5">
                        <input
                            ref={fileInputRef}
                            type="file"
                            accept=".zip,application/zip"
                            className="hidden"
                            onChange={(event) => handleSelectFile(event.target.files?.[0] ?? null)}
                        />

                        <button
                            type="button"
                            onClick={() => fileInputRef.current?.click()}
                            className="flex w-full flex-col items-center justify-center gap-2 rounded-xl border border-dashed border-slate-300 bg-slate-50/70 px-4 py-7 text-center transition hover:border-blue-400 hover:bg-blue-50/60"
                        >
                            <FileArchive className="size-7 text-slate-400"/>
                            <span className="text-sm font-medium text-gray-800">
                                {selectedFile ? selectedFile.name : '选择备份文件（.zip）'}
                            </span>
                            <span className="text-xs text-gray-500">
                                {selectedFile
                                    ? `大小 ${formatBytes(selectedFile.size)}，点击可重新选择`
                                    : '点击选择，选中后会自动校验备份内容'}
                            </span>
                        </button>

                        {inspectMutation.isPending && (
                            <div className="flex items-center gap-2 text-sm text-gray-500">
                                <Loader2 className="size-4 animate-spin"/>
                                正在校验备份文件…
                            </div>
                        )}

                        {inspect && (
                            <div className="space-y-4 rounded-xl border border-slate-200 p-4">
                                <div className="grid grid-cols-2 gap-3 text-sm">
                                    <div>
                                        <div className="text-xs text-gray-500">备份时间</div>
                                        <div className="font-medium text-gray-900">{formatTime(inspect.meta.createdAt)}</div>
                                    </div>
                                    <div>
                                        <div className="text-xs text-gray-500">程序版本</div>
                                        <div className="font-medium text-gray-900">{inspect.meta.appVersion || '未知'}</div>
                                    </div>
                                    <div>
                                        <div className="text-xs text-gray-500">数据库大小</div>
                                        <div className="font-medium text-gray-900">{formatBytes(inspect.meta.databaseSize)}</div>
                                    </div>
                                    <div>
                                        <div className="text-xs text-gray-500">来源主机</div>
                                        <div className="font-medium text-gray-900">{inspect.meta.hostname || '未知'}</div>
                                    </div>
                                </div>

                                {inspect.meta.note && (
                                    <div className="text-sm text-gray-600">备注：{inspect.meta.note}</div>
                                )}

                                <div className="overflow-hidden rounded-lg border border-slate-200">
                                    <table className="w-full text-sm">
                                        <thead className="bg-slate-50 text-xs text-gray-500">
                                        <tr>
                                            <th className="px-3 py-2 text-left font-medium">数据</th>
                                            <th className="px-3 py-2 text-right font-medium">备份中</th>
                                            <th className="px-3 py-2 text-right font-medium">当前</th>
                                        </tr>
                                        </thead>
                                        <tbody>
                                        {Object.keys(inspect.tableCounts).length === 0 && (
                                            <tr>
                                                <td colSpan={3} className="px-3 py-3 text-center text-gray-500">
                                                    备份包中没有可识别的数据表
                                                </td>
                                            </tr>
                                        )}
                                        {Object.entries(inspect.tableCounts).map(([table, count]) => (
                                            <tr key={table} className="border-t border-slate-100">
                                                <td className="px-3 py-2 text-gray-800">{tableLabel(table)}</td>
                                                <td className="px-3 py-2 text-right font-medium text-gray-900">{count}</td>
                                                <td className="px-3 py-2 text-right text-gray-500">
                                                    {inspect.currentTables[table] ?? '—'}
                                                </td>
                                            </tr>
                                        ))}
                                        </tbody>
                                    </table>
                                </div>

                                {inspect.hasConfig && inspect.configSummary && (
                                    <div className="rounded-lg bg-slate-50 p-3 text-xs text-gray-600">
                                        <div className="mb-1 font-medium text-gray-800">备份中的配置</div>
                                        <div>账号：{inspect.configSummary.users.length > 0 ? inspect.configSummary.users.join('、') : '无'}</div>
                                        <div>OIDC：{inspect.configSummary.oidcEnabled ? '已启用' : '未启用'}</div>
                                        <div>设备：{inspect.configSummary.devices.length > 0 ? inspect.configSummary.devices.join('、') : '自动检测'}</div>
                                    </div>
                                )}

                                {inspect.warnings.length > 0 && (
                                    <div className="space-y-1 rounded-lg border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900">
                                        {inspect.warnings.map((warning) => (
                                            <div key={warning} className="flex items-start gap-1.5">
                                                <TriangleAlert className="mt-0.5 size-3.5 shrink-0"/>
                                                <span>{warning}</span>
                                            </div>
                                        ))}
                                    </div>
                                )}

                                <div className="space-y-3 border-t border-slate-100 pt-4">
                                    <div className="flex items-center justify-between gap-4">
                                        <div>
                                            <div className="text-sm font-medium text-gray-900">恢复数据库</div>
                                            <div className="text-xs text-gray-500">覆盖配置、短信记录与计划任务</div>
                                        </div>
                                        <Switch
                                            checked={restoreDatabase}
                                            onCheckedChange={setRestoreDatabase}
                                            disabled={inspect.restorableTables.length === 0}
                                            aria-label="恢复数据库"
                                        />
                                    </div>
                                    <div className="flex items-center justify-between gap-4">
                                        <div>
                                            <div className="text-sm font-medium text-gray-900">恢复配置文件</div>
                                            <div className="text-xs text-gray-500">
                                                {inspect.hasConfig
                                                    ? '只替换 App 段（账号/JWT/串口/OIDC），保留当前 database、log、server 配置，重启后生效'
                                                    : '该备份包未包含配置文件'}
                                            </div>
                                        </div>
                                        <Switch
                                            checked={restoreConfig}
                                            onCheckedChange={setRestoreConfig}
                                            disabled={!inspect.hasConfig}
                                            aria-label="恢复配置文件"
                                        />
                                    </div>
                                    {passwordEnabled && (
                                        <div className="space-y-2">
                                            <label htmlFor="restore-password" className="block text-sm font-medium text-gray-800">
                                                当前账号密码
                                            </label>
                                            <Input
                                                id="restore-password"
                                                type="password"
                                                autoComplete="current-password"
                                                value={password}
                                                placeholder="用于确认本次恢复操作"
                                                onChange={(event) => setPassword(event.target.value)}
                                            />
                                        </div>
                                    )}
                                    <div className="flex justify-end">
                                        <Button
                                            variant="destructive"
                                            disabled={!canRestore}
                                            onClick={() => setConfirmOpen(true)}
                                        >
                                            {restoreMutation.isPending
                                                ? <Loader2 className="size-4 animate-spin"/>
                                                : <ArchiveRestore className="size-4"/>}
                                            开始恢复
                                        </Button>
                                    </div>
                                </div>
                            </div>
                        )}

                        {result && (
                            <div className="space-y-2 rounded-xl border border-emerald-200 bg-emerald-50 p-4 text-sm text-emerald-900">
                                <div className="flex items-center gap-2 font-medium">
                                    <CheckCircle2 className="size-4"/>
                                    恢复完成
                                </div>
                                <div className="text-emerald-800/90">
                                    已恢复：
                                    {Object.entries(result.tables).map(([table, count]) => `${tableLabel(table)} ${count} 条`).join('、') || '无数据库数据'}
                                    {result.configRestored ? '；配置文件已更新' : ''}
                                </div>
                                <div className="text-xs text-emerald-800/80">
                                    恢复前备份：{result.preRestoreBackup}
                                    {result.configBackupFile ? `；原配置备份：${result.configBackupFile}` : ''}
                                </div>
                                {result.restartRequired && (
                                    <div className="rounded-lg bg-white/70 p-2 text-xs text-emerald-900">
                                        配置改动需要重启服务才能生效：<code className="rounded bg-slate-900/90 px-1.5 py-0.5 text-[11px] text-white">docker compose restart</code>
                                    </div>
                                )}
                            </div>
                        )}
                    </CardContent>
                </Card>
            </div>

            <BackupCloudSection passwordEnabled={passwordEnabled}/>

            <Card>
                <CardHeader>
                    <CardTitle className="flex items-center gap-2 text-base">
                        <Database className="size-5 text-blue-600"/>
                        服务器上的恢复前备份
                    </CardTitle>
                    <CardDescription>
                        每次恢复前自动生成，最多保留 10 份
                        {historyQuery.data?.directory ? `，目录：${historyQuery.data.directory}` : ''}
                    </CardDescription>
                </CardHeader>
                <CardContent>
                    {historyQuery.isLoading && (
                        <div className="flex items-center gap-2 py-6 text-sm text-gray-500">
                            <Loader2 className="size-4 animate-spin"/>
                            正在读取…
                        </div>
                    )}
                    {!historyQuery.isLoading && (historyQuery.data?.items.length ?? 0) === 0 && (
                        <div className="flex items-center gap-2 py-6 text-sm text-gray-500">
                            <Upload className="size-4"/>
                            暂无自动备份
                        </div>
                    )}
                    {(historyQuery.data?.items.length ?? 0) > 0 && (
                        <div className="divide-y divide-slate-100">
                            {historyQuery.data?.items.map((item) => (
                                <div key={item.name} className="flex items-center justify-between gap-4 py-3">
                                    <div className="min-w-0">
                                        <div className="truncate text-sm font-medium text-gray-900">{item.name}</div>
                                        <div className="text-xs text-gray-500">
                                            {formatTime(item.createdAt)} · {formatBytes(item.size)}
                                        </div>
                                    </div>
                                    <Button
                                        variant="outline"
                                        size="sm"
                                        onClick={() => downloadHistoryBackup(item.name).catch((error: unknown) => {
                                            toast.error(error instanceof Error ? error.message : '下载失败');
                                        })}
                                    >
                                        <Download className="size-4"/>
                                        下载
                                    </Button>
                                </div>
                            ))}
                        </div>
                    )}
                </CardContent>
            </Card>

            <Dialog open={confirmOpen} onOpenChange={setConfirmOpen}>
                <DialogContent>
                    <DialogHeader>
                        <DialogTitle>确认恢复备份？</DialogTitle>
                        <DialogDescription>
                            当前数据会先自动备份到服务器，然后按选择覆盖。恢复过程不可中途取消。
                        </DialogDescription>
                    </DialogHeader>
                    <div className="space-y-1 text-sm text-gray-700">
                        <div>备份文件：{selectedFile?.name}</div>
                        <div>恢复数据库：{restoreDatabase ? '是' : '否'}</div>
                        <div>恢复配置文件：{restoreConfig ? '是（需重启生效）' : '否'}</div>
                    </div>
                    <DialogFooter>
                        <Button variant="outline" onClick={() => setConfirmOpen(false)}>
                            取消
                        </Button>
                        <Button
                            variant="destructive"
                            disabled={restoreMutation.isPending}
                            onClick={() => restoreMutation.mutate()}
                        >
                            {restoreMutation.isPending && <Loader2 className="size-4 animate-spin"/>}
                            确认恢复
                        </Button>
                    </DialogFooter>
                </DialogContent>
            </Dialog>
        </div>
    );
}
