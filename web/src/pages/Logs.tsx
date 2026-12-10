import {useEffect, useMemo, useRef, useState} from 'react';
import {useQuery} from '@tanstack/react-query';
import {toast} from 'sonner';
import {AlertTriangle, ChevronDown, ChevronRight, Download, Loader2, RefreshCw, Search} from 'lucide-react';
import {Button} from '@/components/ui/button';
import {Input} from '@/components/ui/input';
import {PageHeader} from '@/components/PageHeader';
import {downloadLogFile, queryLogs, type LogEntry, type LogQueryParams} from '../api/logs';
import {cn} from '@/lib/utils';

/**
 * 系统日志（只读）。
 *
 * 之前的现实是：日志只写在 /app/logs/sms.log，要看一眼就得 ssh 进 .21 再 tail，
 * 手机上完全没法查。这个页面的目标不是「日志平台」，而是把最常见的三步做成点击：
 * ①出事了 → 只看 WARN/ERROR；②知道大概哪个词 → 搜一下；③要给别人看 → 下载原文件。
 *
 * 所以刻意没有做的：时间范围选择器（下拉读尾部足够，真要按日期查就下载 grep）、
 * 清理/轮转按钮（日志只有一份，界面上给个删按钮迟早会误点）。
 */

const LEVELS = ['DEBUG', 'INFO', 'WARN', 'ERROR'] as const;

const LEVEL_TONE: Record<string, string> = {
    DEBUG: 'border-line bg-surface-2 text-fg-3',
    INFO: 'border-ok/30 bg-ok/10 text-ok',
    WARN: 'border-warn/40 bg-warn/10 text-warn',
    ERROR: 'border-err/40 bg-err/10 text-err',
};

const LEVEL_BAR: Record<string, string> = {
    DEBUG: 'bg-fg-3/40',
    INFO: 'bg-ok/60',
    WARN: 'bg-warn',
    ERROR: 'bg-err',
};

const LIMITS = [200, 500, 1000, 2000] as const;

function fmtSize(bytes: number): string {
    if (!bytes) return '0 B';
    if (bytes < 1024) return `${bytes} B`;
    if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
    return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}

function fmtTime(ms: number): string {
    if (!ms) return '—';
    const d = new Date(ms);
    const p = (n: number) => String(n).padStart(2, '0');
    return `${d.getMonth() + 1}/${d.getDate()} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

/** 时间列只留 时:分:秒.毫秒 —— 日期挤进来会让这一列抢走消息的宽度 */
function shortClock(time: string): string {
    const m = /(\d{2}:\d{2}:\d{2}\.\d{3})/.exec(time);
    return m ? m[1] : time;
}

/** 关键字高亮：把命中的片段包成 <mark>，否则在一屏百来行里根本找不到自己搜的词 */
function Highlight({text, keyword}: { text: string; keyword: string }) {
    if (!keyword.trim()) return <>{text}</>;
    const lower = text.toLowerCase();
    const needle = keyword.toLowerCase();
    const parts: React.ReactNode[] = [];
    let from = 0;
    let idx = lower.indexOf(needle);
    let key = 0;
    while (idx >= 0) {
        if (idx > from) parts.push(text.slice(from, idx));
        parts.push(
            <mark key={key++} className="rounded bg-warn/25 px-0.5 text-fg">
                {text.slice(idx, idx + needle.length)}
            </mark>,
        );
        from = idx + needle.length;
        idx = lower.indexOf(needle, from);
    }
    parts.push(text.slice(from));
    return <>{parts}</>;
}

function LogRow({entry, keyword}: { entry: LogEntry; keyword: string }) {
    const [open, setOpen] = useState(false);
    const hasFields = entry.fields.trim().length > 0;
    const canExpand = hasFields || Boolean(entry.raw && entry.raw !== entry.msg);

    let prettyFields = entry.fields;
    if (hasFields) {
        try {
            prettyFields = JSON.stringify(JSON.parse(entry.fields), null, 2);
        } catch {
            // 解析不了就原样显示：宁可丑，不能把信息吃掉
        }
    }

    return (
        <div className={cn('group flex gap-2 px-3 py-1.5 font-mono text-[11.5px] leading-[1.55] hover:bg-surface-2/60',
            entry.level === 'ERROR' && 'bg-err/[0.04]')}>
            <span className={cn('mt-[3px] h-[calc(1.55em-6px)] w-[2px] shrink-0 rounded-full',
                LEVEL_BAR[entry.level] ?? 'bg-line')}/>
            <span className="shrink-0 text-fg-3 tabular-nums" title={entry.time}>
                {shortClock(entry.time)}
            </span>
            <span
                className={cn('mt-px h-fit shrink-0 rounded border px-1 text-[10px] font-semibold uppercase tracking-wide',
                    LEVEL_TONE[entry.level] ?? 'border-line bg-surface-2 text-fg-3')}>
                {entry.level || '—'}
            </span>
            <div className="min-w-0 flex-1">
                <div className="flex items-start gap-1.5">
                    {canExpand && (
                        <button
                            type="button"
                            onClick={() => setOpen((v) => !v)}
                            className="mt-[1px] shrink-0 text-fg-3 transition-colors hover:text-brand"
                            title={open ? '收起明细' : '展开明细'}
                        >
                            {open ? <ChevronDown className="size-3"/> : <ChevronRight className="size-3"/>}
                        </button>
                    )}
                    <span className="min-w-0 break-words text-fg">
                        <Highlight text={entry.msg} keyword={keyword}/>
                    </span>
                </div>
                <div className="mt-0.5 text-[10px] text-fg-3">
                    <Highlight text={entry.caller} keyword={keyword}/>
                </div>
                {open && (
                    <pre className="mt-1.5 mb-1 max-h-64 overflow-auto whitespace-pre-wrap break-all rounded border border-line bg-surface-2/70 p-2 text-[11px] text-fg-2">
                        {prettyFields || entry.raw}
                    </pre>
                )}
            </div>
        </div>
    );
}

export default function Logs() {
    const [levels, setLevels] = useState<string[]>([]);
    const [keywordInput, setKeywordInput] = useState('');
    const [keyword, setKeyword] = useState('');
    const [limit, setLimit] = useState<number>(500);
    const [auto, setAuto] = useState(false);
    const [downloading, setDownloading] = useState(false);
    const [showOlderHint, setShowOlderHint] = useState(true);
    const debounceRef = useRef<number | null>(null);

    // 搜索防抖 350ms：日志查询要读文件，逐键触发等于每敲一个字都摸一遍磁盘
    useEffect(() => {
        if (debounceRef.current) window.clearTimeout(debounceRef.current);
        debounceRef.current = window.setTimeout(() => setKeyword(keywordInput.trim()), 350);
        return () => {
            if (debounceRef.current) window.clearTimeout(debounceRef.current);
        };
    }, [keywordInput]);

    const params: LogQueryParams = useMemo(() => ({
        level: levels.length ? levels.join(',') : undefined,
        keyword: keyword || undefined,
        limit,
    }), [levels, keyword, limit]);

    const {data, isLoading, isFetching, error, refetch, dataUpdatedAt} = useQuery({
        queryKey: ['system-logs', params],
        queryFn: () => queryLogs(params),
        refetchInterval: auto ? 5000 : false,
        // 自动刷新时不要「窗口聚焦才刷」，人正盯着看
        refetchOnWindowFocus: false,
    });

    const entries = data?.entries ?? [];
    const file = data?.file;

    const toggleLevel = (lv: string) =>
        setLevels((prev) => (prev.includes(lv) ? prev.filter((x) => x !== lv) : [...prev, lv]));

    const onDownload = async () => {
        setDownloading(true);
        try {
            await downloadLogFile();
            toast.success('已开始下载');
        } catch (e) {
            toast.error(e instanceof Error ? e.message : '下载失败');
        } finally {
            setDownloading(false);
        }
    };

    return (
        <div className="space-y-4">
            <PageHeader
                title="系统日志"
                description="服务端运行日志。只读——日志只有一份，界面上不做删除与清空。默认只读文件尾部，更早的内容请下载后 grep。"
                action={
                    <div className="flex items-center gap-2">
                        <Button size="sm" variant="outline" onClick={() => refetch()} disabled={isFetching}>
                            {isFetching ? <Loader2 className="size-3.5 animate-spin"/> : <RefreshCw className="size-3.5"/>}
                            刷新
                        </Button>
                        <Button size="sm" onClick={onDownload} disabled={downloading}>
                            {downloading ? <Loader2 className="size-3.5 animate-spin"/> : <Download className="size-3.5"/>}
                            下载原文件
                        </Button>
                    </div>
                }
            />

            {/* ===== 控制条 ===== */}
            <div className="rounded-md border border-line bg-surface px-4 py-3">
                <div className="flex flex-wrap items-center gap-x-4 gap-y-3">
                    <div className="flex items-center gap-1.5">
                        <span className="text-[11px] font-semibold text-fg-3">级别</span>
                        <button
                            type="button"
                            onClick={() => setLevels([])}
                            className={cn(
                                'rounded-md border px-2 py-1 text-[11px] font-semibold transition-colors',
                                levels.length === 0
                                    ? 'border-brand/40 bg-brand-soft text-brand'
                                    : 'border-line bg-surface-2 text-fg-2 hover:text-fg',
                            )}
                        >
                            全部
                        </button>
                        {LEVELS.map((lv) => (
                            <button
                                key={lv}
                                type="button"
                                onClick={() => toggleLevel(lv)}
                                className={cn(
                                    'rounded-md border px-2 py-1 text-[11px] font-semibold transition-colors',
                                    levels.includes(lv)
                                        ? LEVEL_TONE[lv]
                                        : 'border-line bg-surface-2 text-fg-3 hover:text-fg-2',
                                )}
                            >
                                {lv}
                            </button>
                        ))}
                    </div>

                    <div className="relative min-w-[200px] flex-1">
                        <Search className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-fg-3"/>
                        <Input
                            value={keywordInput}
                            onChange={(e) => setKeywordInput(e.target.value)}
                            placeholder="搜关键字：手机号、设备 id、串口、error 文案…"
                            className="h-8 w-full rounded-md border-line bg-surface-2 pl-8 text-xs text-fg placeholder:text-fg-3 focus:border-brand"
                        />
                    </div>

                    <div className="flex items-center gap-1.5">
                        <span className="text-[11px] font-semibold text-fg-3">条数</span>
                        <div className="flex overflow-hidden rounded-md border border-line">
                            {LIMITS.map((n) => (
                                <button
                                    key={n}
                                    type="button"
                                    onClick={() => setLimit(n)}
                                    className={cn(
                                        'px-2 py-1 text-[11px] font-semibold transition-colors',
                                        limit === n ? 'bg-brand text-brand-fg' : 'bg-surface-2 text-fg-3 hover:text-fg-2',
                                    )}
                                >
                                    {n}
                                </button>
                            ))}
                        </div>
                    </div>

                    <label className="flex cursor-pointer items-center gap-1.5 text-[11px] font-semibold text-fg-3">
                        <input
                            type="checkbox"
                            checked={auto}
                            onChange={(e) => setAuto(e.target.checked)}
                            className="size-3.5 accent-[var(--color-brand)]"
                        />
                        自动刷新 5s
                    </label>
                </div>

                {/* 文件信息 */}
                <div className="mt-2.5 flex flex-wrap items-center gap-x-3 gap-y-1 border-t border-line-soft pt-2 text-[10.5px] text-fg-3">
                    {file?.exists ? (
                        <>
                            <span className="font-mono">{file.path}</span>
                            <span>· {fmtSize(file.size)}</span>
                            <span>· 更新于 {fmtTime(file.modTime)}</span>
                            <span>· 返回 {entries.length} 条{data?.scanned ? `（扫描 ${data.scanned} 行）` : ''}</span>
                            {dataUpdatedAt > 0 && (
                                <span className="text-fg-3/70">· 查询于 {fmtTime(dataUpdatedAt)}</span>
                            )}
                        </>
                    ) : (
                        <span className="flex items-center gap-1 text-warn">
                            <AlertTriangle className="size-3"/>
                            日志文件还不存在（服务端尚未写入任何日志，或 log.filename 指向了别的路径）
                        </span>
                    )}
                </div>
            </div>

            {/* 尾部读提示：不解释清楚，用户会以为「日志没了」 */}
            {data?.truncated && showOlderHint && (
                <div className="flex items-start gap-2 rounded-md border border-warn/30 bg-warn/[0.06] px-4 py-2.5 text-[11px] leading-5 text-fg-2">
                    <AlertTriangle className="mt-0.5 size-3.5 shrink-0 text-warn"/>
                    <div className="flex-1">
                        日志文件较大，这里只读了<b>最近的一段</b>（单次上限 4 MB）。更早的记录请点「下载原文件」后用文本工具搜。
                    </div>
                    <button
                        type="button"
                        onClick={() => setShowOlderHint(false)}
                        className="shrink-0 text-fg-3 hover:text-fg"
                    >
                        知道了
                    </button>
                </div>
            )}

            {/* ===== 日志列表 ===== */}
            <div className="overflow-hidden rounded-md border border-line bg-surface">
                <div className="flex items-center justify-between border-b border-line-soft px-3 py-2 text-[11px] font-semibold text-fg-3">
                    <span>最新在上</span>
                    {levels.length > 0 && (
                        <span className="font-normal">已过滤：{levels.join(' / ')}</span>
                    )}
                </div>

                {isLoading ? (
                    <div className="flex items-center justify-center py-16 text-sm text-fg-3">
                        <Loader2 className="mr-2 size-4 animate-spin text-brand"/>
                        正在读取日志
                    </div>
                ) : error ? (
                    <div className="px-4 py-6 text-[12px] text-err">
                        读取失败：{error instanceof Error ? error.message : String(error)}
                    </div>
                ) : entries.length === 0 ? (
                    <div className="px-4 py-16 text-center text-sm text-fg-3">
                        没有匹配的日志
                        {(keyword || levels.length > 0) && (
                            <span className="mt-1 block text-xs text-fg-3/80">
                                换个关键字，或点「全部」看完整内容
                            </span>
                        )}
                    </div>
                ) : (
                    <div className="max-h-[calc(100vh-19rem)] divide-y divide-line-soft/60 overflow-y-auto">
                        {entries.map((e, i) => (
                            <LogRow key={`${e.raw}-${i}`} entry={e} keyword={keyword}/>
                        ))}
                    </div>
                )}
            </div>
        </div>
    );
}
