
const $=id=>document.getElementById(id);
let allTags=[];
function groupKey(name){
  const c=name.trim().charAt(0).toUpperCase();
  return c>="A"&&c<="Z"?c:"#";
}
function render(){
  const q=$("search").value.trim().toLowerCase();
  const list=allTags.filter(t=>!q||t.name.toLowerCase().includes(q));
  const groups={};
  list.forEach(t=>{(groups[groupKey(t.name)]??=[]).push(t);});
  const keys=Object.keys(groups).sort((a,b)=>a==="#"?1:b==="#"?-1:a<b?-1:1);
  $("index").innerHTML=keys.map(k=>`<a href="#g-${k}">${k}</a>`).join("");
  $("groups").innerHTML=keys.map(k=>`
    <h2 id="g-${k}">${k}</h2>
    <div class="chips">${groups[k].map(t=>
      `<span class="chip" data-tag="${t.name}">${t.name} <small>${t.count}</small></span>`).join("")}</div>`).join("");
  $("empty").style.display=list.length?"none":"block";
  document.querySelectorAll("[data-tag]").forEach(el=>el.onclick=()=>openPreview(el.dataset.tag));
}
async function openPreview(name){
  $("modalTitle").textContent="标签："+name;
  $("modalGrid").innerHTML='<span class="muted">加载中…</span>';
  $("modalRandom").href="/v1/random?tag="+encodeURIComponent(name);
  $("modalRandomJson").href="/v1/random?tag="+encodeURIComponent(name)+"&format=json";
  $("modal").classList.add("open");
  const r=await fetch("/v1/tag/"+encodeURIComponent(name)+"/preview");
  if(!r.ok){$("modalGrid").innerHTML='<span class="muted">暂无预览</span>';return;}
  const data=await r.json();
  $("modalGrid").innerHTML=data.images.map(i=>
    `<img src="${i.url}" alt="${name}" loading="lazy" onclick="window.open('${i.url}','_blank')">`).join("");
}
$("modalClose").onclick=()=>$("modal").classList.remove("open");
$("modal").onclick=e=>{if(e.target.id==="modal")e.target.classList.remove("open");};
$("search").oninput=render;
(async()=>{
  const data=await (await fetch("/v1/tags")).json();
  allTags=data.tags;
  render();
})();
