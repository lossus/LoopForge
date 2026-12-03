#!/usr/bin/env python3
"""Replay reviewed English source literals on a new LoopForge checkout."""
import argparse,collections,hashlib,json,pathlib,re,subprocess,sys
FMT=re.compile(r"%(?:\[[0-9]+\])?[-+# 0]*(?:[0-9]+|\*)?(?:\.(?:[0-9]+|\*))?(?:\[[0-9]+\])?[vTtbcdoOqxXUeEfFgGspw%]")
MARK=re.compile(r"\{\{[^{}]+\}\}|__LF\d+__")
def schema_shape(x):
    if isinstance(x,dict):return {k: ("<localized>" if k in ("description","title") and isinstance(v,str) else schema_shape(v)) for k,v in x.items()}
    if isinstance(x,list):return [schema_shape(v) for v in x]
    return x
def validate(old,new):
    if not new.strip():raise ValueError("empty translation")
    if FMT.findall(old)!=FMT.findall(new):raise ValueError("format directives differ")
    if collections.Counter(MARK.findall(old))!=collections.Counter(MARK.findall(new)):raise ValueError("template placeholders differ")
    if old.lstrip().startswith("{") and '"type"' in old:
        try:o=json.loads(old)
        except ValueError:return
        if schema_shape(o)!=schema_shape(json.loads(new)):raise ValueError("JSON schema contract changed")
def main():
    p=argparse.ArgumentParser()
    p.add_argument("--root",default=".")
    p.add_argument("--inventory",required=True)
    p.add_argument("--catalog",default="scripts/backend-english-reviewed.json")
    p.add_argument("--apply",action="store_true")
    p.add_argument("--report",required=True)
    p.add_argument("--strict",action="store_true")
    a=p.parse_args();root=pathlib.Path(a.root).resolve()
    records=json.loads(pathlib.Path(a.inventory).read_text())["records"]
    catalog=json.loads(pathlib.Path(a.catalog).read_text())
    index=collections.defaultdict(list)
    for r in records:index[(r["file"],r["scope"],r["text"])].append(r)
    edits=collections.defaultdict(list);miss=[];used=set()
    for c in catalog:
        key=(c["file"],c["scope"],c["source"])
        if key in used:raise ValueError("duplicate catalog key")
        used.add(key);matches=index.get(key,[])
        if not matches:
            miss.append({"file":c["file"],"scope":c["scope"],"reason":"source changed or already translated"});continue
        if len(matches)!=c["count"] or any(r["context"] not in c["contexts"] for r in matches):
            miss.append({"file":c["file"],"scope":c["scope"],"reason":"occurrence/context changed"});continue
        try:validate(c["source"],c["english"])
        except ValueError as e:raise ValueError(f"{c['file']} {c['scope']}: {e}") from e
        for r in matches:edits[r["file"]].append((r,c["english"]))
    if a.strict and miss:
        print(json.dumps({"unmatched":miss},ensure_ascii=False,indent=2));sys.exit(2)
    pending={}
    for file,items in edits.items():
        dest=(root/file).resolve()
        if not dest.is_relative_to(root):raise ValueError("path escape")
        data=dest.read_bytes()
        digest=hashlib.sha256(data).hexdigest()
        if any(r["file_sha256"]!=digest for r,en in items):raise ValueError("inventory source changed: "+file)
        last=len(data)
        for r,en in sorted(items,key=lambda x:x[0]["start"],reverse=True):
            start,end=r["start"],r["end"]
            if not 0<=start<end<=last:raise ValueError("overlapping or stale source span")
            replacement=json.dumps(en,ensure_ascii=False).encode("utf8")
            data=data[:start]+replacement+data[end:];last=start
        pending[dest]=data
    if a.apply:
        for dest,data in pending.items():dest.write_bytes(data)
    report={"catalog_entries":len(catalog),"matched_entries":len(catalog)-len(miss),"matched_literals":sum(map(len,edits.values())),"files":len(edits),"unmatched":miss,"remaining_candidates":[r for r in records if (r["file"],r["scope"],r["text"]) not in used or (r["file"] not in edits)]}
    pathlib.Path(a.report).write_text(json.dumps(report,ensure_ascii=False,indent=2))
    print({k:v if not isinstance(v,list) else len(v) for k,v in report.items()})
if __name__=="__main__":main()
