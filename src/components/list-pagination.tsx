"use client";
import { Button } from "@/components/ui/button";
import type { PageResult } from "@/lib/pagination";

// Mirrors the range the API accepts; the server clamps anything else.
const PAGE_SIZES = [20, 50, 100, 200];

export function ListPagination({data,onPage,onSize,loading=false}:{data:Pick<PageResult<unknown>,"total"|"page"|"pageSize">;onPage:(page:number)=>void;onSize?:(size:number)=>void;loading?:boolean}) {
  const pages=Math.max(1,Math.ceil(data.total/data.pageSize));
  const sizes=PAGE_SIZES.includes(data.pageSize)?PAGE_SIZES:[...PAGE_SIZES,data.pageSize].sort((a,b)=>a-b);
  return <div className="flex flex-wrap items-center justify-between gap-3 border-t p-4 text-xs text-muted-foreground" aria-label="列表分页">
    <span role="status">共 {data.total} 条 · 第 {data.page} / {pages} 页{loading ? " · 加载中…" : ""}</span>
    <div className="flex flex-wrap items-center gap-3">
      {onSize && <label className="flex items-center gap-1.5">
        <span>每页</span>
        <select
          aria-label="每页条数"
          value={data.pageSize}
          disabled={loading}
          onChange={(event)=>onSize(Number(event.target.value))}
          className="rounded-md border bg-white px-2 py-1 text-xs disabled:opacity-50"
        >
          {sizes.map((size)=><option key={size} value={size}>{size}</option>)}
        </select>
        <span>条</span>
      </label>}
      <div className="flex gap-2">
        <Button type="button" size="sm" variant="outline" disabled={loading || data.page<=1} onClick={()=>onPage(data.page-1)}>上一页</Button>
        <Button type="button" size="sm" variant="outline" disabled={loading || data.page>=pages} onClick={()=>onPage(data.page+1)}>下一页</Button>
      </div>
    </div>
  </div>;
}
