import { clsx, type ClassValue } from "clsx"
import { twMerge } from "tailwind-merge"

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs))
}

/**
 * 长标识的短显示：`ak_37adbd2517…4512d8`
 *
 * 为什么要短显示：设备 ID（dev_xxx UUID，40 字符）和 AccessKey（ak_xxx，35 字符）
 * 都是无意义长串，完整铺在列表里会 `break-all` 折成两三行，把一行 40px 的行高撑成 80px，
 * 一屏看不了几台设备；而它们又必须能复制——所以「短显示 + 点击复制 + title 全量」。
 *
 * 前缀（dev_ / ak_）整体保留在前段里，识别种类靠它，不能截掉。
 */
export function shortId(value: string | undefined | null, head = 13, tail = 4): string {
    if (!value) return '';
    // head+tail+1 以上才有省略的意义：刚好等长时省掉省略号反而更长
    if (value.length <= head + tail + 1) return value;
    return `${value.slice(0, head)}…${value.slice(-tail)}`;
}
