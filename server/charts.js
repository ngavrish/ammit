const LIMIT_TITLES=/*@LIMIT_TITLES@*/;
function limitTitle(name){ return LIMIT_TITLES[name] || name }
function humanize(text){
  return String(text).replace(/\b(limits|timeouts)\.[a-z_]+/g, m=>LIMIT_TITLES[m] ? "the "+LIMIT_TITLES[m].charAt(0).toLowerCase()+LIMIT_TITLES[m].slice(1) : m);
}
const COLORS=["#CD7F32","#0EA5E9","#10B981","#EF4444","#8B5CF6","#0891B2","#D97706","#3B82F6","#DB2777","#0D9488",
  "#EA580C","#6366F1","#16A34A","#B8862B","#A855F7","#E11D48","#0284C7","#65A30D","#C026D3","#64748B"];
const THEME=(()=>{
  const cs=getComputedStyle(document.documentElement);
  const v=(n,d)=>(cs.getPropertyValue(n)||"").trim()||d;
  return {axis:v("--chart-axis","#4A5568"), grid:v("--chart-grid","rgba(15,21,32,.07)"),
    tick:v("--chart-tick","rgba(15,21,32,.14)"), zero:v("--chart-zero","rgba(15,21,32,.35)"),
    label:v("--chart-label","#0F1520"), sep:v("--chart-sep","#FFFFFF"), bad:v("--bad","#DC2626")};
})();
const main=document.getElementById("main");
let panels=[], spec={};
let local=null;

async function fetchLocal(){
  local=await (await fetch("/charts/local")).json();
}
async function saveLocal(){
  const r=await fetch("/charts/local",{method:"POST",
    headers:{"Content-Type":"application/json"},body:JSON.stringify(local)});
  if(!r.ok){
    document.getElementById("note").textContent=await r.text();
    await fetchLocal();
    return;
  }
  boot();
}

const HERE=Intl.DateTimeFormat().resolvedOptions().timeZone||"UTC";
const ZONES=[...new Set([HERE,"UTC","Europe/Berlin","Europe/Paris","Europe/London",
  "Europe/Moscow","America/New_York","America/Los_Angeles","Asia/Tokyo"])];
let zone = localStorage.getItem("ammit.tz") || HERE;

function fillZones(){
  const sel=document.getElementById("tz");
  sel.innerHTML=ZONES.map(z=>'<option value="'+z+'"'+(z===zone?" selected":"")+'>'+
    z.replace(/_/g," ")+(z===HERE?" (this machine)":"")+'</option>').join("");
  sel.onchange=()=>{ zone=sel.value; localStorage.setItem("ammit.tz",zone); load(); };
}

function tzFmt(){
  const day=new Intl.DateTimeFormat("en-GB",{timeZone:zone,day:"2-digit",month:"short"});
  const min=new Intl.DateTimeFormat("en-GB",{timeZone:zone,hour:"2-digit",minute:"2-digit",hour12:false});
  const sec=new Intl.DateTimeFormat("en-GB",{timeZone:zone,hour:"2-digit",minute:"2-digit",second:"2-digit",hour12:false});
  return (u,splits)=>{
    const fine=splits.length>1 && splits[1]-splits[0]<60;
    return splits.map((t,i)=>{
      const d=new Date(t*1000);
      const hm=fine?sec.format(d):min.format(d);
      return (i===0||hm==="00:00") ? hm+"\n"+day.format(d) : hm;
    });
  };
}

function hours(){
  const on=document.querySelector(".span.on");
  return on ? +on.dataset.h : 12;
}

let pickedWindow=false;
async function windowForNewest(){
  if(pickedWindow) return; pickedWindow=true;
  try{
    const rows=await (await fetch("/charts/runs")).json();
    if(!rows.length) return;
    const ageH=(Date.now()/1000 - rows[0].started)/3600;
    const fits=[...document.querySelectorAll(".span")]
      .map(b=>+b.dataset.h).sort((a,b)=>a-b).find(h=>h>ageH);
    const want=fits||168;
    document.querySelectorAll(".span").forEach(x=>
      x.classList.toggle("on", +x.dataset.h===want));
  }catch(e){/* leave the default */}
}
let runs=[], scope="runs", chosen="";
const PAGES=/*@PAGES@*/;
const ALLTIME=PAGES.filter(p=>p.allTime).map(p=>p.key);

function shade(r){
  if(!r.finished) return "going";
  const v=(r.verdict||"").toUpperCase();
  if(v==="ABANDONED") return "abandoned";
  if(/PASS|GREEN|DONE|APPROVE|SHIPPED/.test(v)) return "green";
  if(!v) return "";
  return "red";
}
function ago(sec){ return sec ? dur(sec) : "—" }
function when(t){return new Date(t*1000).toLocaleString()}

function windowMs(){
  if(chosen){
    const rs=[chosen,...WITH].map(id=>runs.find(x=>x.run===id)).filter(Boolean);
    if(rs.length) return [Math.floor(Math.min(...rs.map(r=>r.started))*1000-2000),
      Math.ceil(Math.max(...rs.map(r=>r.finished||Date.now()/1000))*1000+2000)];
  }
  const to=Date.now();return[to-hours()*3600e3,to];
}
const WITH=(new URLSearchParams(location.search).get("with")||"").split(",").map(x=>x.trim()).filter(Boolean);
function runParam(){ return chosen?"&run="+encodeURIComponent([chosen,...WITH].join(",")):"" }

const secs = t => t > 1e12 ? t/1000 : t;

function pivot(cols,rows,opts){
  opts=opts||{};
  const ti=cols.indexOf("time"),mi=cols.indexOf("metric"),vi=cols.indexOf("value");
  if(ti<0||vi<0) return null;
  const times=[...new Set(rows.map(r=>secs(+r[ti])))].sort((a,b)=>a-b);
  const at=new Map(times.map((t,i)=>[t,i]));
  const names=mi<0?["value"]:[...new Set(rows.map(r=>String(r[mi])))];
  const data=[times,...names.map(()=>new Array(times.length).fill(null))];
  for(const r of rows){
    const i=at.get(secs(+r[ti])); const j=mi<0?0:names.indexOf(String(r[mi]));
    if(i==null||j<0) continue;
    const v=r[vi]==null?null:+r[vi];
    if(opts.agg==="sum"&&v!=null&&data[j+1][i]!=null) data[j+1][i]+=v; else data[j+1][i]=v;
  }
  if(opts.acc==="cumsum") names.forEach((n,j)=>{
    if(LIMIT.test(n)) return;
    let run=null; const col=data[j+1];
    for(let k=0;k<col.length;k++){ if(col[k]!=null){ run=(run||0)+col[k]; } if(run!=null) col[k]=run; }
  });
  return {data,names};
}

function trim(v){ return String(+(+v).toFixed(2)) }
function short(v){
  if(v==null) return "";
  const a=Math.abs(v);
  return a>=1e9 ? trim(v/1e9)+"G" : a>=1e6 ? trim(v/1e6)+"M" : a>=1e3 ? trim(v/1e3)+"k" : trim(v);
}
const TIME_WORDS=/*@TIME_WORDS@*/;
function count(n,one,many){ return trim(n)+" "+(n===1?one:many) }
function dur(v){
  if(v==null) return "";
  const W=TIME_WORDS, a=Math.abs(v), neg=v<0?"-":"";
  if(a<60) return neg+count(a<10?+a.toFixed(1):Math.round(a),W.second,W.seconds);
  if(a<3600){ const m=Math.floor(a/60), sec=Math.round(a%60); return neg+count(m,W.minute,W.minutes)+(sec?" "+count(sec,W.second,W.seconds):"") }
  if(a<172800){ const h=Math.floor(a/3600), m=Math.round((a%3600)/60); return neg+count(h,W.hour,W.hours)+(m?" "+count(m,W.minute,W.minutes):"") }
  const d=Math.floor(a/86400), h=Math.round((a%86400)/3600);
  return neg+count(d,W.day,W.days)+(h?" "+count(h,W.hour,W.hours):"");
}
const mb=v=>v==null?"":Math.abs(v)>=1024?trim(v/1024)+" GB":short(v)+" MB";
const ms=v=>v==null?"":Math.abs(v)<1000?count(Math.round(v),TIME_WORDS.millisecond,TIME_WORDS.milliseconds):dur(v/1000);
const UNITS={
  currencyUSD:{name:"USD", tick:v=>"$"+short(v), val:v=>"$"+(+v).toFixed(Math.abs(v)<10?3:2)},
  s:{name:"seconds", tick:dur, val:dur},
  ms:{name:"milliseconds", tick:v=>ms(v), val:v=>ms(v)},
  m:{name:"minutes", tick:v=>dur(v*60), val:v=>dur(v*60)},
  mbytes:{name:"MB", tick:mb, val:mb},
  bytes:{name:"bytes", tick:v=>short(v)+"B", val:v=>short(v)+"B"},
  percent:{name:"%", tick:v=>trim(v)+"%", val:v=>Math.round(v)+"%"},
  short:{name:"", tick:short, val:trim},
};
function clockOf(U,vs){
  const k=U===UNITS.ms?1/1000:U===UNITS.m?60:1, W=TIME_WORDS;
  const nz=vs.filter(v=>v).map(v=>Math.abs(v*k)), low=nz.length?Math.min(...nz):1;
  const [d,one,many]=low<1?[1/1000,W.millisecond,W.milliseconds]:low<60?[1,W.second,W.seconds]:low<3600?[60,W.minute,W.minutes]:[3600,W.hour,W.hours];
  return {name:many, tick:v=>{ if(v==null) return ""; const n=+(v*k/d).toFixed(2); return n.toLocaleString("en-US")+" "+(Math.abs(n)===1?one:many); }};
}
const isClock=U=>U===UNITS.s||U===UNITS.ms||U===UNITS.m;
const TIME_INCRS=[1,2,5,10,15,30,60,120,300,600,900,1800,3600,7200,10800,14400,21600,43200,86400,172800,604800];
const COUNT_INCRS=[1,2,5,10,20,50,100,200,500,1000,2000,5000,10000,20000,50000,100000,200000,500000,1e6,2e6,5e6,1e7];
function incrsOf(U){
  if(U===UNITS.s) return TIME_INCRS;
  if(U===UNITS.ms) return [1,2,5,10,20,50,100,200,500].concat(TIME_INCRS.map(x=>x*1000));
  if(U===UNITS.m) return TIME_INCRS.map(x=>x/60).filter(x=>x>=1);
  if(U===UNITS.currencyUSD||U===UNITS.percent||U===UNITS.mbytes||U===UNITS.bytes||U===UNITS.short) return null;
  return COUNT_INCRS;   // turns, tokens, runs, findings, processes, requests/min - anything named
}
function niceStep(top,U){
  const inc=incrsOf(U);
  if(inc){ return inc.find(x=>top/x<=6)||inc[inc.length-1]; }
  const raw=top/5, m=Math.pow(10,Math.floor(Math.log10(raw))), f=raw/m;
  return (f<=1?1:f<=2?2:f<=5?5:10)*m;
}
function unitOf(u){
  u=(u||"").trim();
  if(!u) return UNITS.short;
  if(UNITS[u]) return UNITS[u];
  if(/^(min|mins|minutes)$/.test(u)) return UNITS.m;
  if(/^(sec|secs|seconds)$/.test(u)) return UNITS.s;
  return {name:u, tick:short, val:v=>trim(v)+" "+u};
}

function axisWidth(u,values,i,cycle){
  const ax=u.axes[i];
  if(cycle>1) return ax._size;
  let w=ax.ticks.size+ax.gap+8;
  const longest=(values||[]).reduce((a,v)=>String(v).length>a.length?String(v):a,"");
  if(longest){ u.ctx.font=ax.font[0]; w+=u.ctx.measureText(longest).width/devicePixelRatio; }
  return Math.ceil(w);
}

const zooms=new WeakMap();
function zoomOf(box){
  const key=scope+"|"+chosen+"|"+hours();
  let z=zooms.get(box);
  if(!z||z.key!==key){ z={key,x:null,y:null}; zooms.set(box,z); }
  return z;
}

const LABEL_FONT='600 12px "Plus Jakarta Sans","Inter",system-ui,sans-serif';

function rowsOf(payload,by){
  let cols=null, rows=[];
  for(const s of payload.series||[]){
    if(!s||s.error||!(s.rows||[]).length) continue;
    const c=s.columns||[]; const ti=c.indexOf("time"),vi=c.indexOf("value"),li=c.indexOf("label");
    let mi=c.indexOf("metric"); if(by&&c.indexOf(by)>=0) mi=c.indexOf(by);
    if(ti<0||vi<0) continue;
    if(!cols) cols=["time","metric","value","label"];
    for(const r of s.rows) rows.push([r[ti], mi<0?"value":r[mi], r[vi], li<0?null:r[li]]);
  }
  let lo=Infinity, hi=-Infinity;
  for(const r of rows){ if(LIMIT.test(String(r[1]))) continue; const v=+r[2]; if(r[2]==null||isNaN(v)||v===0) continue; const t=secs(+r[0]); if(t<lo) lo=t; if(t>hi) hi=t; }
  if(lo<=hi) rows=rows.filter(r=>{ if(LIMIT.test(String(r[1]))) return true; const t=secs(+r[0]); return t>=lo&&t<=hi; });
  return {cols:cols||[],rows};
}
const LIMIT=/^(limits|timeouts|loops)\.|limit|cap|ceiling/i;
function colourFor(name,i){
  const v=String(name).toUpperCase();
  if(/ABANDON/.test(v)) return "#A0AEC0";
  if(/PASS|GREEN|DONE|APPROVE|SHIPPED/.test(v)) return "#22C55E";
  if(/RED|FAIL|BLOCK|ERROR|REFUSE/.test(v)) return "#EF4444";
  if(/STOP|CUT|KILL|TIMEOUT/.test(v)) return "#FB923C";   // ammit's hand, not the work's verdict
  if(/NONE|RUNNING/.test(v)) return "#0EA5E9";
  if(/UNKNOWN|\?/.test(v)) return "#A0AEC0";
  return COLORS[i%COLORS.length];
}
const FONT='"Plus Jakarta Sans","Inter",system-ui,sans-serif';

function drawSeries(box,payload,kind){
  const bad=(payload.series||[]).find(s=>s&&s.error);
  if(bad){box.classList.remove("drawn");box.innerHTML='<div class=err>'+bad.error+'</div>';return}
  box._payload=payload;
  const P=payload.panel||{};
  const all=rowsOf(payload,box.dataset.by||(P.by||[])[0]);
  const p=pivot(all.cols,all.rows,P);
  box.classList.toggle("drawn", !!(p&&p.data[0].length));
  if(!p||!p.data[0].length){box.innerHTML='<div class=empty>nothing in this window</div>';return}
  box.dataset.metrics=p.names.join(" ");
  const U=unitOf(payload.panel&&payload.panel.unit);
  const Z=zoomOf(box);
  const from=payload.from/1000, to=payload.to/1000;
  let dlo=Infinity, dhi=-Infinity;
  p.names.forEach((n,i)=>{ if(LIMIT.test(n)) return;
    p.data[i+1].forEach((v,k)=>{ if(v!=null){ const t=p.data[0][k]; if(t<from||t>to) return; if(t<dlo) dlo=t; if(t>dhi) dhi=t; } }); });
  if(dlo===Infinity){ dlo=p.data[0][0]; dhi=p.data[0][p.data[0].length-1]; }
  const legendFmt=new Intl.DateTimeFormat("en-GB",{timeZone:zone,day:"2-digit",month:"short",
    hour:"2-digit",minute:"2-digit",second:"2-digit",hour12:false});
  {
    const peak=p.data.slice(1).map(col=>Math.max(...col.filter(v=>v!=null).map(Math.abs),-Infinity));
    const asc=kind==="columns"||kind==="stacked";
    const order=p.names.map((_,i)=>i).sort((a,b)=>(LIMIT.test(p.names[a])?1:0)-(LIMIT.test(p.names[b])?1:0)||(asc?peak[a]-peak[b]:peak[b]-peak[a]));
    p.names=order.map(i=>p.names[i]); p.data=[p.data[0]].concat(order.map(i=>p.data[i+1]));
  }
  const isLim=p.names.map(n=>LIMIT.test(n));
  if(kind==="series"||!kind){
    const sparse=p.names.every((n,i)=>LIMIT.test(n)||p.data[i+1].filter(v=>v!=null).length<=2);
    if(sparse) kind="columns";
  }
  const own=p.data.slice(1);
  let cols=own, order=p.names.map((_,i)=>i);
  if(kind==="columns"||kind==="stacked"){
    const n=p.data[0].length; let floor=new Array(n).fill(0);
    cols=p.names.map((_,i)=>{
      if(isLim[i]) return own[i];
      const col=new Array(n); let last=0;
      for(let k=0;k<n;k++){
        let v=own[i][k];
        if(v==null) v = kind==="stacked" ? last : 0;   // a running total keeps its last value; a count is zero
        last=v; col[k]=floor[k]+v; floor[k]=col[k];
      }
      return col;
    });
    order=p.names.map((_,i)=>i).filter(i=>!isLim[i]).reverse().concat(p.names.map((_,i)=>i).filter(i=>isLim[i]));
  }
  const data=[p.data[0]].concat(order.map(i=>cols[i]));
  const series=order.map(i=>{
    const n=p.names[i], color=colourFor(n,i);
    const s={label:isLim[i]?limitTitle(n):n,stroke:color,width:1.4,
      value:(u,v,si,k)=>{const o=own[i][k]; return o==null?"—":U.val(o)}};
    if(isLim[i]) return {...s,scale:"lim",dash:[6,4],width:1};
    if(kind==="scatter") return {...s,paths:()=>null,points:{show:true,size:6,fill:color,stroke:color}};
    if(kind==="columns") return {...s,paths:uPlot.paths.bars({size:[0.7,80],align:0}),fill:color,width:0,points:{show:false}};
    if(kind==="stacked") return {...s,fill:color+"55",width:1,points:{show:false}};
    return s;
  });
  const opts={
    width:box.clientWidth||900,
    height:Math.max(360, Math.round(innerHeight*0.66)),
    scales:{
      x:{time:true,range:(u,min,max)=>{
        if(Z.x) return Z.x;
        const lo=Math.max(dlo,from), hi=Math.min(dhi,to);
        if(!(hi>lo)) return [lo-600, lo+600];
        const pad=(hi-lo)*0.015; return [lo-pad, hi+pad];
      }},
      y:{auto:()=>!Z.y, range:(u,min,max)=>Z.y||uPlot.rangeNum(min,max,0.1,true)},
      lim:{from:"y",range:(u,min,max)=>[min,max]},
    },
    cursor:{drag:{x:true,y:true,uni:30,dist:6,setScale:false},
            bind:{dblclick:(u,targ,handler)=>e=>{ Z.x=Z.y=null; u.setData(u.data); }}},
    hooks:{setSelect:[u=>{
      const sel=u.select;
      if(!(sel.width>0||sel.height>0)) return;
      const W=u.over.clientWidth, H=u.over.clientHeight;
      const alongX=sel.width>0 && sel.width<W-1;
      const alongY=sel.height>0 && sel.height<H-1;
      if(alongX) Z.x=[u.posToVal(sel.left,"x"), u.posToVal(sel.left+sel.width,"x")];
      if(alongY) Z.y=[u.posToVal(sel.top+sel.height,"y"), u.posToVal(sel.top,"y")];
      u.setSelect({left:0,top:0,width:0,height:0},false);
      if(alongX) u.setScale("x",{min:Z.x[0],max:Z.x[1]});
      if(alongY) u.setScale("y",{min:Z.y[0],max:Z.y[1]});
    }]},
    axes:[{stroke:THEME.axis,grid:{stroke:THEME.grid},ticks:{stroke:THEME.tick},size:44,
           values:tzFmt(),
           label:"time ("+zone.replace(/_/g," ")+")",labelSize:26,labelFont:LABEL_FONT,labelGap:10},
          {stroke:THEME.axis,grid:{stroke:THEME.grid},ticks:{stroke:THEME.tick},
           size:axisWidth,
           ...(incrsOf(U)?{incrs:incrsOf(U)}:{}),
           values:(u,vs)=>{ const f=isClock(U)?clockOf(U,vs).tick:U.tick; return vs.map(v=>v==null?"":f(v)); },
           label:isClock(U)?"how long":(U.name||"value"),labelSize:22,labelFont:LABEL_FONT,labelGap:4}],
    series:[{value:(u,t)=>t==null?"—":legendFmt.format(new Date(t*1000))},...series],
  };
  box.innerHTML="";
  const u=new uPlot(opts,data,box);
  if(Z.x) u.setScale("x",{min:Z.x[0],max:Z.x[1]});
  if(Z.y) u.setScale("y",{min:Z.y[0],max:Z.y[1]});
}

function finals(payload,by){
  const P=payload.panel||{};
  const all=rowsOf(payload,by||(P.by||[])[0]), p=pivot(all.cols,all.rows,P);
  if(!p) return {parts:[],limit:null};
  let limit=null; const parts=[];
  p.names.forEach((n,i)=>{
    const col=p.data[i+1]; let v=null;
    for(let k=col.length-1;k>=0;k--) if(col[k]!=null){v=col[k];break}
    if(LIMIT.test(n)){ if(v!=null) limit={name:n,value:v}; return; }
    if(v!=null) parts.push({name:n,value:v});
  });
  parts.sort((a,b)=>b.value-a.value);
  return {parts,limit};
}
function drawBars(box,payload){
  const bad=(payload.series||[]).find(s=>s&&s.error);
  if(bad){box.classList.remove("drawn");box.innerHTML='<div class=err>'+bad.error+'</div>';return}
  box._payload=payload;
  const P=payload.panel||{};
  const all=rowsOf(payload,box.dataset.by||(P.by||[])[0]); let limit=null; let rows=[];
  for(const r of all.rows){
    const v=r[2]==null?null:+r[2]; if(v==null||isNaN(v)) continue;
    const name=String(r[1]);
    if(LIMIT.test(name)){ limit={name,value:v}; continue; }
    rows.push({t:secs(+r[0]),name,value:v,label:r[3]==null?null:String(r[3])});
  }
  if(P.agg==="sum"){
    const by=new Map();
    for(const x of rows){ const g=by.get(x.name); if(g){ g.value+=x.value; g.t=Math.max(g.t,x.t); } else by.set(x.name,{t:x.t,name:x.name,value:x.value,label:null}); }
    rows=[...by.values()].sort((a,b)=>b.value-a.value);
  }
  box.classList.toggle("drawn", rows.length>0);
  if(!rows.length){box.innerHTML='<div class=empty>nothing in this window</div>';return}
  const U=unitOf(payload.panel&&payload.panel.unit);
  const Z=zoomOf(box);
  const metrics=[...new Set(rows.map(x=>x.name))];
  const groups=new Map();
  rows.sort((a,b)=>a.t-b.t).forEach(x=>{ const k=x.label!=null?x.label+" "+x.t:String(x.t); if(!groups.has(k)) groups.set(k,{t:x.t,label:x.label,bars:[]}); groups.get(k).bars.push(x); });
  const when=new Intl.DateTimeFormat("en-GB",{timeZone:zone,day:"2-digit",month:"short",hour:"2-digit",minute:"2-digit",hour12:false});
  const short=new Intl.DateTimeFormat("en-GB",{timeZone:zone,day:"2-digit",month:"short"});
  let gs=[...groups.values()];
  const oneEach=gs.every(g=>g.bars.length===1), distinct=metrics.length===rows.length;
  const byName=oneEach&&distinct;
  gs.forEach(g=>{ g.title = g.label!=null ? g.label : (byName ? g.bars[0].name : when.format(new Date(g.t*1000))); });
  const seen={}; gs.forEach(g=>{seen[g.title]=(seen[g.title]||0)+1});
  gs.forEach(g=>{ if(seen[g.title]>1) g.title+=" "+when.format(new Date(g.t*1000)); });
  box.dataset.metrics=metrics.concat(gs.map(g=>g.title)).join(" ");
  const f=document.getElementById("filters").style.display!=="none" ? filterValues() : null;
  const total=gs.length;
  if(f){
    if(f.name) gs=gs.filter(g=>g.title.toLowerCase().includes(f.name));
    if(f.sf) gs=gs.filter(g=>g.t>=f.sf);
    if(f.st) gs=gs.filter(g=>g.t<=f.st+86399);
  }
  if(Z.x) gs=gs.filter(g=>g.t>=Z.x[0]&&g.t<=Z.x[1]);
  if(!gs.length){box.innerHTML='<div class=empty>no run matches that</div>';return}
  const esc=t=>String(t).replace(/[<&"]/g,x=>x==="<"?"&lt;":x==="&"?"&amp;":"&quot;");
  const colour=n=>COLORS[metrics.indexOf(n)%COLORS.length];
  const W=box.clientWidth||900, H=Math.max(320,Math.round(innerHeight*0.45));
  const L=78, R=16, T=18, B=(byName?34:62)+30, pw=W-L-R, ph=H-T-B;
  const top=Math.max(...gs.flatMap(g=>g.bars.map(x=>x.value)), limit?limit.value:0)||1;
  const nice=niceStep(top,U);
  const ymax=Math.ceil(top/nice)*nice||1;
  const y=v=>T+ph-(v/ymax)*ph;
  const slot=pw/gs.length, per=metrics.length, bw=Math.max(2,Math.min(36,(slot*0.72)/per));
  let g='';
  const C=isClock(U)?clockOf(U,[nice]):U;
  for(let v=0;v<=ymax+1e-9;v+=nice) g+='<line x1="'+L+'" x2="'+(W-R)+'" y1="'+y(v)+'" y2="'+y(v)+'" stroke="'+(v?THEME.grid:THEME.zero)+'"/>'+
    '<text x="'+(L-8)+'" y="'+(y(v)+4)+'" text-anchor="end" font-size="11" fill="'+THEME.axis+'">'+esc(C.tick(v))+'</text>';
  const every=Math.ceil(gs.length/Math.max(4,Math.floor(pw/(byName?60:92))));
  const showVal=gs.length*per<=24;
  const share=v=>limit?Math.round(100*v/limit.value)+"%":"";
  const cols=gs.map((gr,i)=>{
    const x0=L+slot*i+(slot-bw*per)/2;
    const bars=gr.bars.map((x,j)=>{
      const bx=x0+bw*j, hot=limit&&x.value>=limit.value;
      const tip=gr.title+(per>1?" - "+x.name:"")+": "+U.val(x.value)+(limit?" ("+share(x.value)+" of the "+limitTitle(limit.name).toLowerCase()+")":"");
      return '<g data-tip="'+esc(tip)+'"><rect x="'+bx.toFixed(1)+'" y="'+y(x.value).toFixed(1)+'" width="'+bw.toFixed(1)+'" height="'+Math.max(0.5,y(0)-y(x.value)).toFixed(1)+
        '" fill="'+(hot?"#EF4444":colour(x.name))+'" rx="1.5"/>'+
        (showVal?'<text x="'+(bx+bw/2).toFixed(1)+'" y="'+(y(x.value)-4).toFixed(1)+'" text-anchor="middle" font-size="10.5" fill="'+THEME.label+'">'+esc(U.val(x.value))+(limit?'<tspan fill="'+THEME.axis+'"> '+share(x.value)+'</tspan>':'')+'</text>':'')+'</g>';
    }).join("");
    const lab=i%every===0 ? (byName
      ? '<text x="'+(L+slot*(i+0.5)).toFixed(1)+'" y="'+(H-B+16)+'" text-anchor="middle" font-size="11" fill="'+THEME.axis+'">'+esc(gr.title)+'</text>'
      : '<text transform="translate('+(L+slot*(i+0.5)).toFixed(1)+','+(H-B+12)+') rotate(35)" font-size="10.5" fill="'+THEME.axis+'">'+esc(gr.label!=null&&seen[gr.label]===1?gr.title:(gr.label||"")+" "+short.format(new Date(gr.t*1000)))+'</text>') : '';
    return bars+lab;
  }).join("");
  const lim=limit?'<line x1="'+L+'" x2="'+(W-R)+'" y1="'+y(limit.value).toFixed(1)+'" y2="'+y(limit.value).toFixed(1)+'" stroke="#EF4444" stroke-width="1.5" stroke-dasharray="6 4"/>'+
    '<text x="'+(W-R)+'" y="'+(y(limit.value)-5).toFixed(1)+'" text-anchor="end" font-size="11" font-weight="600" fill="#EF4444">'+esc(limitTitle(limit.name)+" = "+C.tick(limit.value))+'</text>':'';
  const keys=per>1?metrics.map(m=>'<i style="background:'+colour(m)+'"></i>'+esc(m)).join(""):'';
  const note=(gs.length<total?gs.length+" of "+total+" - ":"")+(limit?"hover a column for its share of the limit - ":"")+"drag across columns to keep a range, double-click for all";
  const xName=byName ? (payload.panel&&/by (phase|agent)/i.test(payload.panel.title) ? payload.panel.title.match(/by (phase|agent)/i)[1].toLowerCase()+"s" : "name") : "runs, in the order they started ("+zone.replace(/_/g," ")+")";
  box.innerHTML='<svg class="candles vbars" width="'+W+'" height="'+H+'" viewBox="0 0 '+W+' '+H+'" font-family="'+FONT.replace(/"/g,"")+'">'+g+cols+lim+axisNames(W,H,L,B,esc(C.name||"value"),esc(xName))+
    '<rect class=sel x="0" y="'+T+'" width="0" height="'+ph+'" fill="#CD7F32" fill-opacity=".15" style="display:none"/></svg>'+
    '<div class=keys>'+keys+'<span>'+esc(note)+'</span></div>';
  hoverTips(box);
  const svg=box.querySelector("svg"), sel=svg.querySelector(".sel");
  let x0=null;
  const px=e=>{const rc=svg.getBoundingClientRect(); return (e.clientX-rc.left)*W/rc.width};
  svg.onmousedown=e=>{x0=px(e); sel.setAttribute("x",x0); sel.setAttribute("width",0); sel.style.display=""; e.preventDefault();};
  svg.onmousemove=e=>{if(x0==null) return; const x=px(e); sel.setAttribute("x",Math.min(x0,x)); sel.setAttribute("width",Math.abs(x-x0));};
  svg.onmouseup=e=>{if(x0==null) return; const x1=px(e); const lo=Math.min(x0,x1), hi=Math.max(x0,x1); x0=null; sel.style.display="none";
    if(hi-lo<6) return;
    const i0=Math.max(0,Math.floor((lo-L)/slot)), i1=Math.min(gs.length-1,Math.floor((hi-L)/slot));
    if(i1<i0) return;
    Z.x=[gs[i0].t, gs[i1].t]; drawBars(box,payload);};
  svg.onmouseleave=()=>{x0=null; sel.style.display="none";};
  svg.ondblclick=()=>{Z.x=null; drawBars(box,payload);};
}

function axisNames(W,H,L,B,yName,xName){
  return '<text transform="translate(13,'+((H-B)/2+8).toFixed(0)+') rotate(-90)" text-anchor="middle" font-size="12" font-weight="600" fill="'+THEME.label+'">'+yName+'</text>'+
    '<text x="'+(L+(W-L)/2).toFixed(0)+'" y="'+(H-4)+'" text-anchor="middle" font-size="12" font-weight="600" fill="'+THEME.label+'">'+xName+'</text>';
}

function hoverTips(box){
  const svg=box.querySelector("svg"); if(!svg) return;
  let tip=box.querySelector(".tip");
  if(!tip){ tip=document.createElement("div"); tip.className="tip"; box.appendChild(tip); }
  svg.addEventListener("mousemove",e=>{
    const g=e.target.closest("g[data-tip]");
    if(!g){ tip.style.display="none"; return; }
    tip.textContent=g.dataset.tip; tip.style.display="block";
    const rc=box.getBoundingClientRect();
    let x=e.clientX-rc.left+14, y=e.clientY-rc.top-30;
    if(x+tip.offsetWidth>rc.width-8) x=e.clientX-rc.left-tip.offsetWidth-14;
    tip.style.left=x+"px"; tip.style.top=Math.max(0,y)+"px";
  });
  svg.addEventListener("mouseleave",()=>{tip.style.display="none"});
}

function filterValues(){
  const day=id=>{const v=document.getElementById(id).value; return v?Math.floor(new Date(v).getTime()/1000):0};
  return {name:document.getElementById("q").value.trim().toLowerCase(), sf:day("sf"), st:day("st"), ff:day("ff"), ft:day("ft")};
}

function drawCandles(box,payload){
  const bad=(payload.series||[]).find(s=>s&&s.error);
  if(bad){box.classList.remove("drawn");box.innerHTML='<div class=err>'+bad.error+'</div>';return}
  box._payload=payload;
  const P=payload.panel||{};
  const col=box.dataset.by||(P.by||[])[0];
  const byName=!!(col&&col!=="time");
  const all=rowsOf(payload,byName?col:null);
  let lo=Infinity, hi=-Infinity;
  for(const r of all.rows){ if(LIMIT.test(String(r[1]))) continue; const t=secs(+r[0]); if(t<lo) lo=t; if(t>hi) hi=t; }
  const bucket=byName?0:(TIME_INCRS.find(x=>(hi-lo)/x<=40)||604800);
  const by=new Map(); let limit=null;
  for(const r of all.rows){ const v=r[2]==null?null:+r[2]; if(v==null||isNaN(v)) continue;
    if(LIMIT.test(String(r[1]))){ limit={name:String(r[1]),value:v}; continue; }
    const k=byName?String(r[1]):Math.floor(secs(+r[0])/bucket)*bucket; if(!by.has(k)) by.set(k,[]); by.get(k).push(v); }
  const q=(a,f)=>{const i=(a.length-1)*f, lo=Math.floor(i), hi=Math.ceil(i); return a[lo]+(a[hi]-a[lo])*(i-lo)};
  let stat=[...by.keys()].map(k=>{const a=by.get(k).slice().sort((x,y)=>x-y);
    return {k,t:byName?0:k,n:a.length,min:a[0],max:a[a.length-1],q1:q(a,.25),q3:q(a,.75),avg:a.reduce((x,y)=>x+y,0)/a.length}});
  stat.sort(byName?((a,b)=>b.avg-a.avg):((a,b)=>a.t-b.t));
  const days=stat;
  box.classList.toggle("drawn", days.length>0);
  if(!days.length){box.innerHTML='<div class=empty>nothing in this window</div>';return}
  const U=unitOf(P.unit);
  box.dataset.metrics=byName?stat.map(s=>s.k).join(" "):days.length+" days";
  const W=box.clientWidth||900, H=Math.max(300,Math.round(innerHeight*0.45));
  const L=78, R=12, T=14, B=70, pw=W-L-R, ph=H-T-B;
  const top=Math.max(...stat.map(s=>s.max), limit?limit.value:0)||1;
  const typical=(()=>{const all=[].concat(...[...by.values()]).filter(v=>v>0).sort((a,b)=>a-b); return all.length?all[Math.floor(all.length/2)]:1})();
  const log=top/Math.max(typical,1e-9)>20 && U!==UNITS.percent;
  const positive=[].concat(...[...by.values()]).filter(v=>v>0);
  const ymin=log?Math.max(Math.min(...positive)*0.8,1e-3):0;
  const nice=log?0:niceStep(top,U);
  const ymax=log?top*1.15:Math.ceil(top/nice)*nice;
  const y=log?(v=>T+ph-(Math.log(Math.max(v,ymin)/ymin)/Math.log(ymax/ymin))*ph):(v=>T+ph-(v/ymax)*ph);
  const gridAt=log?((incrsOf(U)||[1,2,5,10,20,50,100,200,500,1e3,2e3,5e3,1e4,2e4,5e4,1e5,2e5,5e5,1e6]).filter(v=>v>=ymin&&v<=ymax)):null;
  const slot=pw/stat.length, bw=Math.max(6,Math.min(72,slot*0.6));
  const day=new Intl.DateTimeFormat("en-GB",{timeZone:zone,day:"2-digit",month:"short"});
  const esc=t=>String(t).replace(/[<&"]/g,x=>x==="<"?"&lt;":x==="&"?"&amp;":"&quot;");
  let g='';
  const ticks=log?gridAt:(()=>{const o=[]; for(let v=0;v<=ymax+1e-9;v+=nice) o.push(v); return o})();
  const C=isClock(U)?clockOf(U,ticks):U;
  for(const v of ticks) g+='<line x1="'+L+'" x2="'+(W-R)+'" y1="'+y(v)+'" y2="'+y(v)+'" stroke="'+(v?THEME.grid:THEME.zero)+'"/>'+
    '<text x="'+(L-8)+'" y="'+(y(v)+4)+'" text-anchor="end" font-size="11" fill="'+THEME.axis+'">'+esc(C.tick(v))+'</text>';
  const every=Math.ceil(stat.length/12);
  const clock=new Intl.DateTimeFormat("en-GB",{timeZone:zone,hour:"2-digit",minute:"2-digit",hour12:false});
  const nameOf=s=>byName?s.k:(bucket&&bucket<86400?clock:day).format(new Date(s.t*1000));
  const noun=byName||(bucket&&bucket<86400)?(P.noun||"point"):"run";
  const c=stat.map((s,i)=>{const x=L+slot*(i+0.5);
    const tip=nameOf(s)+': '+s.n+' '+noun+(s.n===1?'':'s')+', min '+U.val(s.min)+', average '+U.val(s.avg)+', max '+U.val(s.max);
    return '<g data-tip="'+esc(tip)+'">'+
      '<line x1="'+x+'" x2="'+x+'" y1="'+y(s.max)+'" y2="'+y(s.min)+'" stroke="'+THEME.axis+'" stroke-width="1.5"/>'+
      (s.n>1?'<rect x="'+(x-bw/2)+'" y="'+y(s.q3)+'" width="'+bw+'" height="'+Math.max(1,y(s.q1)-y(s.q3))+'" fill="#CD7F32" fill-opacity=".55" stroke="#CD7F32" rx="2"/>':'')+
      '<line x1="'+(x-bw/2-3)+'" x2="'+(x+bw/2+3)+'" y1="'+y(s.avg)+'" y2="'+y(s.avg)+'" stroke="'+THEME.label+'" stroke-width="2"/>'+
      (i%every===0?'<text x="'+x+'" y="'+(H-B+16)+'" text-anchor="middle" font-size="11" fill="'+THEME.axis+'">'+esc(nameOf(s))+'</text>':'')+
      '</g>'});
  const lim=limit?'<line x1="'+L+'" x2="'+(W-R)+'" y1="'+y(limit.value).toFixed(1)+'" y2="'+y(limit.value).toFixed(1)+'" stroke="#EF4444" stroke-width="1.5" stroke-dasharray="6 4"/>'+
    '<text x="'+(W-R)+'" y="'+(y(limit.value)-5).toFixed(1)+'" text-anchor="end" font-size="11" font-weight="600" fill="#EF4444">'+esc(limitTitle(limit.name)+" = "+C.tick(limit.value))+'</text>':'';
  box.innerHTML='<svg class=candles width="'+W+'" height="'+H+'" viewBox="0 0 '+W+' '+H+'" font-family="'+FONT.replace(/"/g,"")+'">'+g+c.join("")+lim+
    axisNames(W,H,L,B,esc((C.name||"value")+(log?", logarithmic":"")),byName?esc(col+"s, the usual first"):(bucket&&bucket<86400?"time, in buckets of "+dur(bucket)+" ("+zone.replace(/_/g," ")+")":"day ("+zone.replace(/_/g," ")+")"))+'</svg>'+
    '<div class=keys><span>wick: the least to the most - body: the middle half - line: the average'+(limit?' - dashed: '+esc(limitTitle(limit.name)):'')+(log?' - logarithmic axis: the typical and the worst are both readable':'')+'</span></div>';
  hoverTips(box);
}

function drawStats(box,payload){
  const s=payload.series[0]||{};
  if(s.error){box.classList.remove("drawn");box.innerHTML='<div class=err>'+s.error+'</div>';return}
  const c=s.columns||[]; const mi=c.indexOf("metric"), vi=c.indexOf("value"), ui=c.indexOf("unit");
  const rows=(s.rows||[]).filter(r=>r[vi]!=null);
  box.classList.toggle("drawn", rows.length>0);
  if(!rows.length){box.innerHTML='<div class=empty>nothing yet</div>';return}
  const when=new Intl.DateTimeFormat("en-GB",{timeZone:zone,day:"2-digit",month:"short",year:"numeric"});
  const esc=t=>String(t).replace(/[<&]/g,x=>x==="<"?"&lt;":"&amp;");
  const show=(v,u)=>{
    if(u==="moment") return when.format(new Date(secs(+v)*1000));
    const U=unitOf(u); const n=+v;
    if(U===UNITS.currencyUSD) return "$"+n.toLocaleString("en-GB",{minimumFractionDigits:2,maximumFractionDigits:2});
    if(U===UNITS.m) return Math.round(n).toLocaleString("en-GB")+" "+TIME_WORDS.minutes;
    if(U===UNITS.s||U===UNITS.ms) return U.val(n);
    if(u==="tokens") return short(n)+" tokens";
    return Math.round(n).toLocaleString("en-GB");
  };
  box.dataset.metrics=rows.map(r=>r[mi]).join(" ");
  box.innerHTML='<div class=stats>'+rows.map(r=>'<div class=stat><b>'+esc(show(r[vi],ui<0?"":r[ui]))+'</b><span>'+esc(r[mi])+'</span></div>').join("")+'</div>';
  const tiles=[...box.querySelectorAll(".stat b")];
  if(!matchMedia("(prefers-reduced-motion: reduce)").matches) rows.forEach((r,i)=>{
    const u=ui<0?"":r[ui]; if(u==="moment"||isNaN(+r[vi])) return;
    const el=tiles[i], target=+r[vi], t0=performance.now(), T=700;
    const step=now=>{const k=Math.min(1,(now-t0)/T), e=1-Math.pow(1-k,3);
      el.textContent=show(target*e,u); if(k<1) requestAnimationFrame(step);};
    requestAnimationFrame(step);
  });
}

function drawTimeline(box,payload){
  const bad=(payload.series||[]).find(s=>s&&s.error);
  if(bad){box.classList.remove("drawn");box.innerHTML='<div class=err>'+bad.error+'</div>';return}
  const all=rowsOf(payload);
  const from=payload.from/1000, to=payload.to/1000;
  const spans=all.rows.map(r=>({start:secs(+r[0]),row:String(r[1]),end:secs(+r[2]),label:r[3]==null?String(r[1]):String(r[3])}))
    .filter(x=>x.end>x.start&&x.end>=from&&x.start<=to);
  box.classList.toggle("drawn", spans.length>0);
  if(!spans.length){box.innerHTML='<div class=empty>nothing in this window</div>';return}
  const every=[...new Set(spans.map(x=>x.row))];
  const FOLD=12, folded=every.length>FOLD&&!box._unfolded;
  const rows=folded?every.slice(0,FOLD):every;
  const labels=[...new Set(spans.map(x=>x.label))];
  box.dataset.metrics=rows.concat(labels).join(" ");
  const lo=Math.max(from, Math.min(...spans.map(x=>x.start)));
  const hi=Math.min(to, Math.max(...spans.map(x=>x.end)));
  const W=hi-lo||1, pct=t=>(100*(Math.min(Math.max(t,lo),hi)-lo)/W).toFixed(3)+"%";
  const hm=new Intl.DateTimeFormat("en-GB",{timeZone:zone,hour:"2-digit",minute:"2-digit",hour12:false});
  const full=new Intl.DateTimeFormat("en-GB",{timeZone:zone,day:"2-digit",month:"short",hour:"2-digit",minute:"2-digit",second:"2-digit",hour12:false});
  const esc=t=>String(t).replace(/[<&"]/g,x=>x==="<"?"&lt;":x==="&"?"&amp;":"&quot;");
  const colour=l=>COLORS[labels.indexOf(l)%COLORS.length];
  const html=rows.map(r=>'<div class=r><span class=n title="'+esc(r)+'">'+esc(r)+'</span><span class=t>'+
    spans.filter(x=>x.row===r).map(x=>{
      const w=100*(Math.min(x.end,hi)-Math.max(x.start,lo))/W;
      return '<span class=s style="left:'+pct(x.start)+';width:'+w.toFixed(3)+'%;background:'+colour(x.label)+
        '" title="'+esc(x.label)+': '+full.format(new Date(x.start*1000))+' → '+full.format(new Date(x.end*1000))+' ('+dur(x.end-x.start)+')">'+
        (w>4?esc(x.label)+(w>14?' <i>'+dur(x.end-x.start)+'</i>':''):'')+'</span>';
    }).join("")+'</span></div>').join("");
  const steps=[60,120,300,600,900,1800,3600,7200,10800,21600,43200,86400];
  const step=steps.find(st=>W/st<=7)||86400;
  let ticks=""; for(let t=Math.ceil(lo/step)*step;t<=hi;t+=step) ticks+='<span style="left:'+pct(t)+'">'+hm.format(new Date(t*1000))+'</span>';
  const keys=labels.length>1||labels[0]!==rows[0] ? '<div class=keys>'+labels.map(l=>'<i style="background:'+colour(l)+'"></i>'+esc(l)).join("")+
    ' <span style="margin-left:14px">'+zone.replace(/_/g," ")+'</span></div>' : '<div class=keys>'+zone.replace(/_/g," ")+'</div>';
  const rowName=payload.panel&&/session/i.test(payload.panel.title)?"agent":/branch/i.test((payload.panel||{}).title)?"run":"phase";
  const fold=folded?'<div class=r><span class=n></span><span><button class=unfold>'+(every.length-FOLD)+' more rows</button></span></div>':'';
  box.innerHTML='<div class=tl><div class=r><span class=n><b>'+rowName+'</b></span><span></span></div>'+html+fold+
    '<div class=ax><span></span><div>'+ticks+'</div></div><div class=ax><span></span><div class=xn>time of day ('+zone.replace(/_/g," ")+')</div></div>'+keys+'</div>';
  const b=box.querySelector(".unfold"); if(b) b.onclick=()=>{box._unfolded=true; drawTimeline(box,payload)};
}

function drawPie(box,payload){
  const bad=(payload.series||[]).find(s=>s&&s.error);
  if(bad){box.classList.remove("drawn");box.innerHTML='<div class=err>'+bad.error+'</div>';return}
  box._payload=payload;
  const parts=finals(payload,box.dataset.by).parts.filter(x=>x.value>0);
  box.classList.toggle("drawn", parts.length>0);
  if(!parts.length){box.innerHTML='<div class=empty>nothing in this window</div>';return}
  box.dataset.metrics=parts.map(x=>x.name).join(" ");
  const U=unitOf(payload.panel&&payload.panel.unit);
  const size=Math.max(260, Math.min(420, Math.round(innerHeight*0.42)));
  const dpr=devicePixelRatio||1, c=document.createElement("canvas");
  c.width=size*dpr; c.height=size*dpr; c.style.width=c.style.height=size+"px";
  const ctx=c.getContext("2d");
  const cx=size/2, cy=size/2, r=size/2-10, hole=r*0.55;
  const esc=t=>String(t).replace(/[<&]/g,x=>x==="<"?"&lt;":"&amp;");
  const off=new Set(); let hot=-1; let arcs=[];
  function draw(){
    const live=parts.filter((_,i)=>!off.has(i));
    const total=live.reduce((a,x)=>a+x.value,0)||1;
    ctx.setTransform(dpr,0,0,dpr,0,0); ctx.clearRect(0,0,size,size);
    arcs=[]; let a=-Math.PI/2;
    parts.forEach((x,i)=>{
      if(off.has(i)) return;
      const b=a+2*Math.PI*x.value/total, mid=(a+b)/2, out=i===hot?6:0;
      const ox=out*Math.cos(mid), oy=out*Math.sin(mid);
      ctx.beginPath(); ctx.moveTo(cx+ox+hole*Math.cos(a),cy+oy+hole*Math.sin(a));
      ctx.arc(cx+ox,cy+oy,r,a,b); ctx.arc(cx+ox,cy+oy,hole,b,a,true); ctx.closePath();
      ctx.fillStyle=COLORS[i%COLORS.length]; ctx.globalAlpha=hot>=0&&i!==hot?0.55:1; ctx.fill(); ctx.globalAlpha=1;
      ctx.strokeStyle=THEME.sep; ctx.lineWidth=2; ctx.stroke();
      arcs.push({i,a,b}); a=b;
    });
    ctx.textAlign="center"; ctx.textBaseline="middle";
    if(hot>=0&&!off.has(hot)){
      const x=parts[hot];
      ctx.fillStyle=COLORS[hot%COLORS.length]; ctx.font='700 13px '+FONT; ctx.fillText(x.name,cx,cy-20);
      ctx.fillStyle=THEME.label; ctx.font='700 18px '+FONT; ctx.fillText(U.val(x.value),cx,cy+2);
      ctx.fillStyle=THEME.axis; ctx.font='500 11px '+FONT; ctx.fillText((100*x.value/total).toFixed(1)+"%",cx,cy+22);
    }else{
      ctx.fillStyle=THEME.label; ctx.font='700 18px '+FONT; ctx.fillText(U.val(total),cx,cy-8);
      ctx.fillStyle=THEME.axis; ctx.font='500 11px '+FONT; ctx.fillText(off.size?"of what is on":"in all",cx,cy+12);
    }
    box.querySelectorAll(".slices tr").forEach((tr,i)=>{
      tr.classList.toggle("off",off.has(i)); tr.classList.toggle("hot",i===hot);
      const share=off.has(i)?"—":(100*parts[i].value/total).toFixed(1)+"%";
      tr.lastElementChild.textContent=share;
    });
  }
  function at(e){
    const rc=c.getBoundingClientRect(), x=e.clientX-rc.left-cx, y=e.clientY-rc.top-cy;
    const d=Math.hypot(x,y); if(d<hole-4||d>r+8) return -1;
    let ang=Math.atan2(y,x); if(ang<-Math.PI/2) ang+=2*Math.PI;
    const hit=arcs.find(s=>ang>=s.a&&ang<s.b); return hit?hit.i:-1;
  }
  c.onmousemove=e=>{const i=at(e); if(i!==hot){hot=i; c.style.cursor=i>=0?"pointer":""; draw();}};
  c.onmouseleave=()=>{hot=-1; draw();};
  c.onclick=e=>{const i=at(e); if(i<0) return; off.has(i)?off.delete(i):off.add(i); if(off.size===parts.length) off.clear(); draw();};
  box.innerHTML='<div class=pie></div>';
  const wrap=box.firstChild; wrap.appendChild(c);
  wrap.insertAdjacentHTML("beforeend",'<table class=slices><tbody>'+parts.map((x,i)=>
    '<tr data-i='+i+'><td><i style="background:'+COLORS[i%COLORS.length]+'"></i>'+esc(x.name)+'</td>'+
    '<td>'+U.val(x.value)+'</td><td></td></tr>').join("")+
    '</tbody></table>');
  wrap.querySelectorAll(".slices tr").forEach(tr=>{
    const i=+tr.dataset.i;
    tr.onmouseenter=()=>{hot=i; draw();}; tr.onmouseleave=()=>{hot=-1; draw();};
    tr.onclick=()=>{off.has(i)?off.delete(i):off.add(i); if(off.size===parts.length) off.clear(); draw();};
  });
  draw();
}

function drawTable(box,payload){
  const s=payload.series[0]||{};
  if(s.error){box.innerHTML='<div class=err>'+s.error+'</div>';return}
  if(!(s.rows||[]).length){box.innerHTML='<div class=empty>nothing in this window</div>';return}
  const cols=s.columns||[];
  const when=new Intl.DateTimeFormat("en-GB",{timeZone:zone,day:"2-digit",month:"short",hour:"2-digit",minute:"2-digit",hour12:false});
  const esc=t=>String(t).replace(/[<&]/g,x=>x==="<"?"&lt;":"&amp;");
  const isMoment=c=>/^(at|started|finished|changed|time|when)$/i.test(c);
  const isMoney=c=>/^(usd|cost|bill)$|_usd$|^usd_/i.test(c);
  const isVerdict=c=>/verdict|ended|outcome|action/i.test(c);
  const cell=(c,v)=>{
    if(v==null||v==="") return '<td class=num>—</td>';
    if(isMoment(c)&&!isNaN(+v)&&+v>1e9) return '<td class=t>'+when.format(new Date(secs(+v)*1000))+'</td>';
    if(isMoney(c)&&!isNaN(+v)) return '<td class=num>$'+(+v).toFixed(Math.abs(+v)<10?3:2)+'</td>';
    if(c==="name"&&LIMIT_TITLES[v]) return '<td><b>'+esc(LIMIT_TITLES[v])+'</b> <small>'+esc(v)+'</small></td>';
    if(isVerdict(c)&&/^[A-Za-z_ ]+$/.test(String(v))) return '<td><i class=verdict style="color:'+colourFor(v,9)+'">'+esc(v)+'</i></td>';
    if(typeof v==="number"||(/^-?\d+(\.\d+)?$/.test(String(v)))) return '<td class=num>'+esc(v)+'</td>';
    return '<td>'+esc(v)+'</td>';
  };
  const th=cols.map(c=>'<th>'+esc(c)+'</th>').join("");
  const tr=s.rows.slice(0,300).map(r=>'<tr>'+r.map((v,i)=>cell(cols[i],v)).join("")+'</tr>').join("");
  box.innerHTML='<table style="width:max-content"><thead><tr>'+th+'</tr></thead><tbody>'+tr+'</tbody></table>';
  const table=box.firstChild, grid=box.closest(".grid,.cards");
  if(grid){
    const unit=grid.getBoundingClientRect().width/12;
    const span=Math.min(12,Math.max(4,Math.ceil((table.offsetWidth+8)/unit)));
    box.closest(".panel").style.gridColumn="span "+span;
  }
  table.style.width="100%";
}

async function load(){
  const [from,to]=windowMs();
  const q=(ALLTIME.includes(scope)?"&scope="+scope:"")+runParam();
  const note=document.getElementById("note");
  let drawn=0;
  await Promise.all(panels.map(async (p,i)=>{
    if(p.kind==="row") return;
    const box=document.getElementById("plot-"+i);
    if(!box) return;
    try{
      const r=await fetch("/charts/data?panel="+i+"&from="+from+"&to="+to+q);
      const payload=await r.json();
        box._kind=p.kind;
      box._draw=(box,payload,kind)=>{
        const by=box.dataset.by||((payload.panel||{}).by||[])[0];
        const k=((payload.panel||{}).kinds||{})[by]||kind||box._kind;
        ({table:drawTable,pie:drawPie,bars:drawBars,timeline:drawTimeline,candles:drawCandles,stats:drawStats}[k]||drawSeries)(box,payload,k);
      };
      box._draw(box,payload,p.kind);
      drawn++;
    }catch(e){ box.innerHTML='<div class=err>'+e+'</div>' }
    box.classList.remove("loading");
  }));
  const withData=[...document.querySelectorAll(".plot")]
    .filter(b=>b.classList.contains("drawn")||b.querySelector("table")).length;
  note.textContent = withData===drawn ? drawn+" panels"
    : withData+" of "+drawn+" panels have data";
  sink();
  sift();
}

function filters(){
  const day=id=>{const v=document.getElementById(id).value;
    return v?Math.floor(new Date(v).getTime()/1000):""};
  const p=new URLSearchParams();
  const n=document.getElementById("q").value.trim();
  if(n) p.set("name",n);
  const sf=day("sf"), st=day("st"), ff=day("ff"), ft=day("ft");
  if(sf) p.set("started_from",sf);
  if(st) p.set("started_to",st+86399);
  if(ff) p.set("finished_from",ff);
  if(ft) p.set("finished_to",ft+86399);
  return p.toString();
}

async function fillRuns(){
  runs=await (await fetch("/charts/runs?"+filters())).json();
}

function drawTiles(){
  document.getElementById("note").textContent=runs.length+" runs";
  if(!runs.length){
    main.innerHTML='<div class=empty>no run matches that</div>';return;
  }
  main.innerHTML='<div class=tiles>'+runs.map(r=>
    '<div class="tile '+shade(r)+'" data-run="'+r.run+'">'+
      '<b>'+(r.name||r.run)+'</b>'+
      '<span class=verdict>'+(r.finished?(r.verdict||"no verdict"):'<i class=dot></i>running')+'</span>'+
      '<dl>'+
        '<dt>started</dt><dd>'+when(r.started)+'</dd>'+
        '<dt>took</dt><dd>'+(r.finished?ago(r.finished-r.started):ago(Date.now()/1000-r.started))+'</dd>'+
        '<dt>turns</dt><dd>'+(r.turns||0)+'</dd>'+
        '<dt>cost</dt><dd>$'+(r.usd||0).toFixed(2)+'</dd>'+
      '</dl></div>').join("")+'</div>';
  main.querySelectorAll(".tile").forEach((t,i)=>{t.style.setProperty("--i",Math.min(i,20));t.onclick=()=>go("/ammit/runs/"+t.dataset.run)});
}

const KIN=[
  ["cost","usd","money","spend","spent","price","dollar","bill","стоимость","деньги","цена","бюджет","доллар"],
  ["time","seconds","second","duration","long","idle","silence","latency","minute","timeout","took","время","длительность","секунд","минут","таймаут","простой"],
  ["memory","mb","mbytes","ram","память"],
  ["tokens","token","cache","context","токен","токены","кэш","контекст"],
  ["turns","turn","ход","ходы","шаг"],
  ["cpu","percent","processor","процессор","процент"],
  ["requests","request","call","calls","запрос","запросы","вызов"],
  ["runs","run","прогон","прогоны"],
  ["phase","phases","фаза","фазы"],
  ["agent","agents","агент","агенты"],
  ["container","containers","контейнер","docker"],
  ["limit","limits","cap","ceiling","against","лимит","предел"],
  ["gate","gates","findings","finding","ворота","замечания"],
  ["processes","process","pids","процесс","процессы"],
  ["died","error","errors","failed","ошибка","ошибки","упал"],
];
function kin(word){
  const out=new Set([word]);
  for(const row of KIN) if(row.some(w=>w===word||w.startsWith(word)&&word.length>2)) row.forEach(w=>out.add(w));
  return [...out];
}
function haystack(sec,i){
  const p=panels[i]||{}, box=sec.querySelector(".plot");
  const U=unitOf(p.unit);
  return [p.title,p.label,humanize(p.title),p.about,p.unit,U.name,box&&box.dataset.metrics]
    .filter(Boolean).join(" \n ").toLowerCase();
}
function sift(){
  const q=document.getElementById("find").value.trim().toLowerCase();
  const words=q.split(/\s+/).filter(Boolean);
  const secs=[...main.querySelectorAll(".panel")];
  let shown=0;
  secs.forEach(sec=>{
    const i=+sec.querySelector(".pact").dataset.i;
    const hay=haystack(sec,i);
    const hit=words.every(w=>kin(w).some(k=>hay.includes(k)));
    sec.classList.toggle("away",!hit);
    if(hit) shown++;
  });
  const note=document.getElementById("note");
  if(words.length) note.textContent=shown+" of "+secs.length+" charts match";
  else if(/charts match$/.test(note.textContent)) note.textContent=secs.length+" panels";
}
document.getElementById("find").oninput=()=>{clearTimeout(window._s);window._s=setTimeout(sift,120)};

function sink(){
  const empties=[...document.querySelectorAll(".panel")]
    .filter(p=>{const b=p.querySelector(".plot");
                return b && !b.classList.contains("drawn") && !b.querySelector("table")});
  document.getElementById("nothing")?.remove();
  if(!empties.length) return;
  const rule=document.createElement("div");
  rule.id="nothing"; rule.className="row";
  rule.textContent="Nothing in this window ("+empties.length+")";
  main.appendChild(rule);
  empties.forEach(p=>main.appendChild(p));
}

async function boot(){
  if(!document.getElementById("tz").options.length) fillZones();
  const picking = scope==="runs" && !chosen;
  document.getElementById("filters").style.display=(picking||ALLTIME.includes(scope))?"flex":"none";
  document.getElementById("seek").style.display=picking?"none":"flex";
  document.getElementById("range").style.display=scope==="window"?"flex":"none";
  if(scope==="window") await windowForNewest();
  if(picking) await fillRuns();
  else if(scope==="runs") await fillRuns();
  {
    const page=PAGES.find(p=>p.key===scope)||{};
    const r0=runs.find(x=>x.run===chosen);
    document.getElementById("pagename").textContent=chosen?(r0&&r0.name||chosen):(page.tab||"Charts");
    document.getElementById("pagesub").textContent=chosen?"one run, "+(r0?when(r0.started):""):
      ({runs:"every run there has been",window:"one window of time",lifetime:"every run at once",
        heal:"the heal loop",model:"the model"})[scope]||"";
  }
  if(picking){ drawTiles(); return; }
  spec=await (await fetch("/charts/panels"+(ALLTIME.includes(scope)?"?scope="+scope:""))).json(); panels=spec.panels;
  const r=runs.find(x=>x.run===chosen);
  const head=r?'<div class=back id=back>every run</div><div class="row head">'+
    (r.name||r.run)+" — "+when(r.started)+" — "+(r.verdict||"running")+
    " — "+(r.turns||0)+" turns — $"+(r.usd||0).toFixed(2)+'</div>':"";
  await fetchLocal();
  const section=(i,colour)=>{const p=panels[i];
    const wide=/^(table|timeline|bars|stats|pie|candles)$/.test(p.kind)?" wide":"";
    return '<section class="panel'+wide+'" style="--g:'+colour+'" title="'+p.title.replace(/"/g,"&quot;")+'"><h2>'+(p.label||humanize(p.title))+
      ((p.by||[]).length>1?'<span class=by>by '+p.by.map((b,k)=>'<button data-i='+i+' data-by="'+b+'" class="'+(k?'':'on')+'">'+b+'</button>').join("")+'</span>':'')+
      '<span class=pact data-i='+i+' data-act=hide>hide</span>'+
      (p.custom?'<span class="pact danger" data-i='+i+' data-act=del>delete</span>':'')+
      '</h2>'+
      (p.about?'<p>'+p.about.replace(/[<&]/g,x=>x==="<"?"&lt;":"&amp;")+'</p>':'')+
      '<div class="plot loading" id=plot-'+i+'></div></section>'};
  const tops=panels.map((p,i)=>p.top&&!p.hidden&&p.kind!=="row"?i:-1).filter(i=>i>=0);
  main.innerHTML=head+'<div class=how>drag along the time axis or the value axis to zoom that axis, '+
    'diagonally for both; double-click a chart to have it all back</div>'+
    (tops.length?'<div class=grid>'+tops.map(i=>section(i,"var(--bronze)")).join("")+'</div>':'')+
    grouped().map(g=>'<div class="row grp" style="--g:'+g.colour+'">'+g.title+'</div>'+
      (g.blurb?'<p class=blurb style="--g:'+g.colour+'">'+g.blurb+'</p>':'')+
      '<div class=cards>'+g.items.map(i=>section(i,g.colour)).join("")+'</div>').join("");
  main.querySelectorAll(".panel").forEach((sec,i)=>sec.style.setProperty("--i",Math.min(i,14)));
  const away=panels.filter(p=>p.kind!=="row"&&p.hidden);
  if(away.length)
    main.innerHTML+='<div class=row>Hidden ('+away.length+')</div><div class=chips>'+
      away.map(p=>'<span class=chip data-t="'+p.title.replace(/"/g,"&quot;")+'">'+
        p.title+'</span>').join("")+'</div>';
  main.querySelectorAll(".pact").forEach(b=>b.onclick=()=>{
    const p=panels[+b.dataset.i];
    if(b.dataset.act==="del"){
      local.panels=local.panels.filter(x=>x.title!==p.title);
      local.hidden=local.hidden.filter(t=>t!==p.title);
    }else if(!local.hidden.includes(p.title)) local.hidden.push(p.title);
    saveLocal();
  });
  main.querySelectorAll(".by button").forEach(b=>b.onclick=()=>{
    const box=document.getElementById("plot-"+b.dataset.i);
    b.parentElement.querySelectorAll("button").forEach(x=>x.classList.toggle("on",x===b));
    box.dataset.by=b.dataset.by;
    if(box._payload&&box._draw) box._draw(box,box._payload,box._kind);
  });
  main.querySelectorAll(".chip").forEach(c=>c.onclick=()=>{
    local.hidden=local.hidden.filter(t=>t!==c.dataset.t);
    saveLocal();
  });
  const back=document.getElementById("back");
  if(back) back.onclick=()=>go("/ammit/runs");
  await load();
}
document.getElementById("refresh").onclick=load;

const dlg=document.getElementById("dlg");
document.getElementById("addchart").onclick=async()=>{
  if(!local) await fetchLocal();
  dlg.showModal();
};
document.getElementById("dlgcancel").onclick=e=>{e.preventDefault();dlg.close()};
document.getElementById("dlgsave").onclick=async e=>{
  e.preventDefault();
  const v=id=>document.getElementById(id).value.trim();
  const err=document.getElementById("dlgerr");
  const queries=v("csql").split(/\n\s*;;\s*\n/).map(x=>x.trim()).filter(Boolean);
  const p={kind:v("ckind"),title:v("ctitle"),about:v("cabout"),unit:v("cunit"),
           height:8,queries:queries};
  if(!p.title){err.textContent="it needs a title";return}
  if(!queries.length){err.textContent="it needs a query";return}
  local.panels=local.panels.filter(x=>x.title!==p.title).concat([p]);
  const r=await fetch("/charts/local",{method:"POST",
    headers:{"Content-Type":"application/json"},body:JSON.stringify(local)});
  if(!r.ok){err.textContent=await r.text();await fetchLocal();return}
  err.textContent="";dlg.close();boot();
};

let ticking=0;
document.querySelectorAll(".tick").forEach(b=>b.onclick=()=>{
  document.querySelectorAll(".tick").forEach(x=>x.classList.toggle("on",x===b));
  clearInterval(ticking);
  const s=+b.dataset.s;
  if(s>0) ticking=setInterval(load, s*1000);
});
document.querySelectorAll(".span").forEach(b=>b.onclick=()=>{
  document.querySelectorAll(".span").forEach(x=>x.classList.toggle("on",x===b));
  load();
});
document.querySelectorAll(".tab[data-scope]").forEach(t=>t.onclick=e=>{
  e.preventDefault(); go(t.getAttribute("href"));
});
["q","sf","st","ff","ft"].forEach(id=>{
  const el=document.getElementById(id);
  el.oninput=()=>{clearTimeout(window._f);window._f=setTimeout(boot,300)};
});
document.getElementById("clear").onclick=()=>{
  ["q","sf","st","ff","ft"].forEach(id=>document.getElementById(id).value="");
  boot();
};
addEventListener("resize",()=>{clearTimeout(window._t);window._t=setTimeout(load,250)});
function go(path){
  if(location.pathname === path){ render(); return; }
  history.pushState(null,"",path);
  if(document.startViewTransition) document.startViewTransition(()=>render());
  else render();
}

const HOW_MONEY="Cost as the Claude SDK reports it per session (total_cost_usd), at public API "+
  "prices for input, cache and output tokens, summed per run. On the subscription nobody is "+
  "billed this; it is what the same tokens would cost.";
const GROUPS=[["currencyUSD","Money (USD)",HOW_MONEY],["s","Time"],["tokens","Tokens"],
  ["turns","Turns"],["mbytes","Memory (MB)"],["percent","Share (%)"],["requests/min","Requests per minute"],
  ["processes","Processes"],["findings","Findings"],["runs","Runs"],
  ["other","Other"],["timeline","On the clock"],["table","Tables"]];
function groupKey(p){
  if(p.kind==="table"||p.kind==="timeline") return p.kind;
  const u=(p.unit||"").trim(), U=unitOf(u);
  if(U===UNITS.m||U===UNITS.ms||U===UNITS.s) return "s";
  return GROUPS.some(g=>g[0]===u) ? u : "other";
}
function grouped(){
  if(spec.sections==="rows"){
    const out=[]; let cur=null;
    panels.forEach((p,i)=>{
      if(p.kind==="row"){ cur={key:"row"+i,title:p.title,blurb:p.about||"",items:[],colour:COLORS[out.length%COLORS.length]}; out.push(cur); return; }
      if(p.hidden||p.top) return;
      if(!cur){ cur={key:"row",title:"Charts",blurb:"",items:[],colour:COLORS[0]}; out.push(cur); }
      cur.items.push(i);
    });
    return out.filter(g=>g.items.length);
  }
  const by=new Map();
  panels.forEach((p,i)=>{
    if(p.kind==="row"||p.hidden||p.top) return;
    if(p.scope==="window"&&chosen) return;   // a chart of many runs has no place on the page of one
    const k=groupKey(p);
    if(!by.has(k)) by.set(k,[]);
    by.get(k).push(i);
  });
  return GROUPS.filter(g=>by.has(g[0])).map((g,n)=>({key:g[0],title:g[1],blurb:g[2]||"",items:by.get(g[0]),colour:COLORS[n%COLORS.length]}));
}

async function render(){
  const parts=location.pathname.split("/").filter(Boolean);   // ammit, view, id?
  const view=parts[1]||"runs";
  chosen = view==="runs" && parts[2] ? parts[2] : "";
  scope  = PAGES.some(p=>p.key===view) ? view : "runs";
  shell.mark(scope);   // a run's page is still under Runs
  await boot();
}

addEventListener("popstate", render);
render();
