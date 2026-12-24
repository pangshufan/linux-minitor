const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const path = require('node:path');

const web = path.join(__dirname,'..','web');
function viewer(getStoredPoints, browserOffset = 0) {
  const elements = new Map();
  const now = Date.now();
  const element = id => {
    if (!elements.has(id)) elements.set(id,{
      value: id === 'range' ? '1h' : '', textContent:'', dataset:{},
      addEventListener(){},replaceChildren(){},
    });
    return elements.get(id);
  };
  const requests=[];
  class BrowserDate extends Date { static now(){return Date.now()+browserOffset;} }
  const context=vm.createContext({
    document:{getElementById:element},
    window:{addEventListener(){},location:{hash:''}},
    URLSearchParams,Date:BrowserDate,Map,Set,Number,Math,JSON,console,
    clearTimeout(){},setTimeout(){return 1;},goToLogin(){},
    fetch:async (url,options) => {
      requests.push({url,method:options?.method||'GET'});
      const stored=getStoredPoints(url);
      const body=url.includes('/history?') ? stored : {
        host_id:'node',online:true,latest_received_ms:stored.at(-1)?.received_ms||0,
        metrics:{collected_at:stored.at(-1)?.collected_at},
      };
      return {ok:true,status:200,headers:{get: name => name === 'Date' ? new Date().toUTCString() : null},json:async()=>body};
    },
  });
  vm.runInContext(fs.readFileSync(path.join(web,'dashboard.js'),'utf8'),context);
  const app=fs.readFileSync(path.join(web,'app.js'),'utf8').replace(/\nroute\(\);\s*$/,'\n');
  vm.runInContext(app,context);
  vm.runInContext("host='node';epoch=1;renderDetail=()=>{};renderChart=()=>{};renderDashboards=()=>{};",context);
  return {
    context,requests,
    async refresh(){await context.refresh(1);},
    chart(){return JSON.parse(vm.runInContext('JSON.stringify(dashboardData())',context));},
  };
}

test('opening a dashboard never polls the Agent or creates chart samples',async()=>{
  let stored=[{received_ms:Date.now()-30000,collected_at:'sample-1',cpu_percent:12}];
  const first=viewer(()=>stored);
  await first.refresh();
  assert.equal(first.chart().length,1);
  assert.ok(first.requests.every(r=>r.method==='GET' && !r.url.includes('/query/')));
  // Agent pushes independently while this browser is not refreshing.
  stored=stored.concat({received_ms:Date.now(),collected_at:'sample-2',cpu_percent:89});
  await first.refresh();
  assert.deepEqual(first.chart(),stored);
  const reopened=viewer(()=>stored);
  await reopened.refresh();
  assert.deepEqual(reopened.chart(),first.chart());
  // A manual current-value query must not inject an unpersisted peak into history.
  vm.runInContext("liveMetrics={metrics:{sample_id:99,collected_at:'unpersisted',windows:[{cpu_percent:{cpu:{busy:100}}}]}}",first.context);
  assert.deepEqual(first.chart(),stored);
  assert.ok(first.requests.every(r=>!r.url.includes('/query/')));
});

test('empty history remains explicitly empty, without fabricated live points',async()=>{
  const view=viewer(()=>[]);
  await view.refresh();
  assert.deepEqual(view.chart(),[]);
});

test('browser clock skew does not discard valid server history',async()=>{
  const stored=[{received_ms:Date.now()-30000,collected_at:'server-time',cpu_percent:22}];
  const view=viewer(()=>stored,2*3600000);
  await view.refresh();
  assert.deepEqual(view.chart(),stored);
});

test('service selection limits processes to its current roots and descendants',()=>{
  const selects=new Map();
  class Select {
    constructor(){this.value='';this.dataset={};this.options=[];}
    get selectedOptions(){return this.options.filter(o=>o.value===this.value);}
    replaceChildren(...options){this.options=options;this.value=options[0]?.value ?? '';}
  }
  const element=id=>{
    if (!selects.has(id)) selects.set(id,new Select());
    return selects.get(id);
  };
  const context=vm.createContext({document:{getElementById:element},Option:class {
    constructor(text,value){this.textContent=text;this.value=value;}
  }});
  vm.runInContext(fs.readFileSync(path.join(web,'dashboard.js'),'utf8'),context);
  vm.runInContext(`
    let points=[];
    var fixture={processes:{services:[
      {key:'service/a',name:'A',process_keys:['process/1/10','process/2/20']},
      {key:'service/b',name:'B',process_keys:['process/3/30']},
      {key:'service/empty',name:'Empty',process_keys:[]}
    ],items:[
      {key:'process/1/10',pid:1,name:'root'},
      {key:'process/2/20',pid:2,name:'child'},
      {key:'process/3/30',pid:3,name:'other'}
    ]}};
    syncDashboardOptions(fixture);
  `,context);
  const keys=()=>element('dashboard-process').options.map(o=>o.value);
  assert.deepEqual(keys(),['','process/1/10','process/2/20']);
  element('dashboard-process').value='process/2/20';
  vm.runInContext('syncDashboardOptions(fixture)',context);
  assert.equal(element('dashboard-process').value,'process/2/20');
  element('dashboard-service').value='service/b';
  vm.runInContext('syncDashboardOptions(fixture)',context);
  assert.deepEqual(keys(),['','process/3/30']);
  assert.equal(element('dashboard-process').value,'');
  element('dashboard-process').value='process/3/30';
  // A restarted PID has a new identity and must not retain the old process selection.
  vm.runInContext("fixture.processes.services[1].process_keys=['process/3/31'];fixture.processes.items[2].key='process/3/31';syncDashboardOptions(fixture)",context);
  assert.deepEqual(keys(),['','process/3/31']);
  assert.equal(element('dashboard-process').value,'');
  element('dashboard-service').value='service/empty';
  vm.runInContext('syncDashboardOptions(fixture)',context);
  assert.deepEqual(keys(),['']);
  element('dashboard-service').value='service/removed';
  vm.runInContext('syncDashboardOptions(fixture)',context);
  assert.deepEqual(keys(),['']);
});

test('Windows physical disks and logical volumes retain distinct labels',()=>{
  const context=vm.createContext({});
  vm.runInContext(fs.readFileSync(path.join(web,'dashboard.js'),'utf8'),context);
  assert.equal(context.diskLabel('disk/windows/physical/0 C:'),'物理磁盘 · 0 C:');
  assert.equal(context.diskLabel('disk/windows/logical/C:'),'逻辑卷 · C:');
  assert.equal(context.diskLabel('disk/8:0/sda'),'sda');
});

test('hardware view separates commit from pagefile and labels PCIe speed',()=>{
  const tables=new Map(),elements=new Map();
  const element=id=>{if(!elements.has(id))elements.set(id,{textContent:''});return elements.get(id);};
  const context=vm.createContext({document:{getElementById:element},detail:{inventory:{issues:{}}},
    table:(id,headers,rows)=>tables.set(id,{headers,rows}),byte:v=>v,percent:v=>v,ratio:(a,b)=>b>0?100*a/b:null});
  vm.runInContext(fs.readFileSync(path.join(web,'dashboard.js'),'utf8'),context);
  context.renderHardwareDetails({memory_slots_total:2,memory_devices:[{populated:true},{populated:false}]},
    {memory_bytes:{commit_used:150,commit_limit:200,pagefile_used:0,pagefile_total:0},page_files:[],issues:{}},{});
  const rows=tables.get('virtual-memory').rows;
  assert.equal(rows[0][0],'提交内存');assert.equal(rows[0][4],75);
  assert.equal(rows[1][0],'页面文件');assert.equal(rows[1][4],'未配置');
  assert.match(element('memory-slots-note').textContent,/1 个已安装槽位，1 个空槽位/);
  assert.equal(context.pcieLinkLabel({pcie_current_speed_code:4,pcie_current_width:16}),'16 GT/s · x16');
  assert.equal(context.pcieLinkLabel({}),'未提供');
});

test('GPU charts keep PDH window values separate from NVML gauges',()=>{
  const plots=[],elements=new Map();
  const element=id=>{if(!elements.has(id))elements.set(id,{replaceChildren(...children){this.children=children;}});return elements.get(id);};
  const pdh='gpu/windows/00000000-00001234/phys_0',nvml='gpu/nvidia/GPU-test';
  const context=vm.createContext({document:{getElementById:element},detail:{inventory:{hardware:{gpus:[{key:'gpu/windows/00000000-00001234',name:'Card'}]}}},percent:v=>v,byte:v=>v});
  vm.runInContext(fs.readFileSync(path.join(web,'dashboard.js'),'utf8'),context);
  context.drawDashboardChart=(title,series,samples,format,note)=>{const plot={title,series,note};plots.push(plot);return plot;};
  const info={[pdh]:{source:'windows_pdh',adapter_key:'gpu/windows/00000000-00001234'},[nvml]:{source:'nvidia_nvml',name:'NVIDIA'}};
  const sample={gpu_info:info,rates:{[pdh]:{busy_percent:70,engine_0_3D:70}},gauges:{[nvml]:{gpu_percent:51,power_milliwatts:100500},[pdh]:{dedicated_used_bytes:1000}}};
  context.renderGPUDashboard({gpu_info:info},[sample]);
  const native=plots.find(p=>p.title.startsWith('NVIDIA') && p.title.endsWith('利用率'));
  const windows=plots.find(p=>p.title.startsWith('Card') && p.title.endsWith('利用率'));
  assert.equal(native.series[0][1](sample),51);assert.match(native.note,/驱动内部采样窗口/);
  assert.equal(windows.series[0][1](sample),70);assert.match(windows.note,/最忙引擎/);
  const power=plots.find(p=>p.title.endsWith('功耗'));
  assert.equal(power.series[0][1](sample),100.5);
  assert.equal(native.series[0][1]({}),undefined);
});

test('history pages stay pinned and are assembled oldest first',async()=>{
  const now=Date.now();
  const all=Array.from({length:401},(_,i)=>({received_ms:now-401+i,cpu_percent:i%100}));
  const view=viewer(url=>{
    if(!url.includes('/history?')) return all;
    const params=new URLSearchParams(url.split('?')[1]);
    const end=all.length-Number(params.get('offset'));
    return all.slice(Math.max(0,end-Number(params.get('limit'))),end);
  });
  await view.refresh();
  const pages=view.requests.filter(r=>r.url.includes('/history?'));
  assert.equal(pages.length,3);
  assert.ok(pages.every(r=>r.url.includes('until_ms='+(now-1))));
  assert.deepEqual(view.chart(),all);
});

test('capability state labels distinguish availability from an observed zero',()=>{
  const elements=new Map();
  const element=id=>{if(!elements.has(id))elements.set(id,{});return elements.get(id);};
  let rows=[];
  const context=vm.createContext({document:{getElementById:element},table:(id,cols,r)=>{rows=r;},date:v=>v});
  vm.runInContext(fs.readFileSync(path.join(web,'dashboard.js'),'utf8'),context);
  context.renderAgentInfo({});
  assert.match(element('agent-build').textContent,/未上报/);
  const states=['unsupported_version','unsupported_os','permission_denied','failed','not_configured','warming_up','ok'];
  context.renderAgentInfo({agent:{version:'test',git_commit:'abc',built_at:'unknown'},capabilities:Object.fromEntries(states.map(state=>[state,{state}]))});
  assert.deepEqual(Array.from(rows,r=>r[1]),['版本不支持','系统不支持','权限不足','采集失败','未配置','等待预热','正常']);
});

test('network segments retain measured zeros and use the selected NIC and window',()=>{
  const context=vm.createContext({});
  vm.runInContext(fs.readFileSync(path.join(web,'dashboard.js'),'utf8'),context);
  const segment={window_ms:5000,elapsed_ms:5001,end_ms:25000,rx_bytes:0,tx_bytes:12};
  const points=[{received_ms:51000,collected_at:new Date(30000).toISOString(),network_averages:{
    'net/a':[segment,{...segment,window_ms:30000,end_ms:30000}],
    'net/b':[{...segment,rx_bytes:88}],
  }}];
  const all=context.networkSegments(points,'net/a','');
  assert.equal(all.size,2);
  assert.equal(all.get(5000)[0].received_ms,46000);
  assert.equal(all.get(5000)[0].rx_bytes,0);
  assert.equal(context.networkSegments(points,'net/b','30000').size,0);
  assert.equal(context.networkSegments(points,'net/b','5000').get(5000)[0].rx_bytes,88);
  assert.equal(context.networkSegments([{}],'net/a','').size,0);
});
