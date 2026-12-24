'use strict';

let dashboardIndexedPoints = null;
let dashboardHistoryKeys = new Set(), dashboardHistoryServices = new Map();
const dashboardColors = ['var(--chart-1)','var(--chart-2)','var(--chart-3)','var(--chart-4)'];
const scalar = value => Number.isFinite(value) ? value.toFixed(1) : '—';
const latency = value => Number.isFinite(value) ? value.toFixed(2) + ' ms' : '—';

function diskLabel(key) {
  if (key.startsWith('disk/windows/physical/')) return '物理磁盘 · ' + key.slice('disk/windows/physical/'.length);
  if (key.startsWith('disk/windows/logical/')) return '逻辑卷 · ' + key.slice('disk/windows/logical/'.length);
  return key.split('/').pop();
}

function dashboardWindow(metrics) {
  const requested = document.getElementById('window').value;
  return requested ? metrics.windows?.find(w => w.requested_ms === Number(requested)) : metrics.windows?.[0];
}

function dashboardOptions(id, entries, placeholder, retainMissing = true) {
  const select = document.getElementById(id);
  const current = select.value;
  const options = new Map(entries);
  if (retainMissing && current && !options.has(current)) options.set(current, (select.selectedOptions[0]?.textContent ?? current).replace(/（已退出）$/, '') + '（已退出）');
  const signature = JSON.stringify([...options]);
  if (signature === select.dataset.options) return;
  select.dataset.options = signature;
  const rows = [...options].map(([value,label]) => new Option(label,value));
  if (placeholder) rows.unshift(new Option(placeholder,''));
  if (!rows.length) rows.push(new Option('未提供',''));
  select.replaceChildren(...rows);
  if (current && options.has(current)) select.value = current;
}

function syncDashboardOptions(metrics) {
  const rates = dashboardWindow(metrics)?.rates ?? {};
  if (dashboardIndexedPoints !== points) {
    dashboardIndexedPoints = points;
    dashboardHistoryKeys = new Set();
    dashboardHistoryServices = new Map();
    for (const point of points) {
      for (const key of Object.keys(point.rates ?? {})) dashboardHistoryKeys.add(key);
      for (const service of point.services ?? []) dashboardHistoryServices.set(service.key, service.name);
    }
  }
  const keys = new Set([...Object.keys(rates), ...dashboardHistoryKeys]);
  for (const [id,prefix] of [['dashboard-disk','disk/'],['dashboard-net','net/']]) {
    dashboardOptions(id, [...keys].filter(k => k.startsWith(prefix)).sort().map(k => [k,prefix === 'disk/' ? diskLabel(k) : k.split('/').pop()]));
  }
  const services = new Map(dashboardHistoryServices);
  for (const s of metrics.processes?.services ?? []) services.set(s.key,s.name);
  dashboardOptions('dashboard-service', [...services]);
  const selectedService = document.getElementById('dashboard-service').value;
  const members = new Set((metrics.processes?.services ?? []).find(s => s.key === selectedService)?.process_keys ?? []);
  dashboardOptions('dashboard-process',(metrics.processes?.items ?? []).filter(p => members.has(p.key)).map(p => [p.key,p.name + ' · PID ' + p.pid]),'选择该服务的进程查看趋势',false);
}

// The same persisted series is used whether or not this page has been open.
// Manual Agent queries update the latest-value cards only, never chart history.
function dashboardData() {
  return points;
}

function drawDashboardChart(title, series, samples, format, note, intervalMS) {
  const card = node('article', undefined, 'dashboard-chart');
  const heading = node('div', undefined, 'dashboard-chart-heading');
  heading.append(node('h3',title));
  card.append(heading);
  const legend = node('div',undefined,'chart-legend');
  series.forEach(([label,accessor],i) => {
    const item = node('span');
    const dot = node('i'); dot.style.backgroundColor = dashboardColors[i % dashboardColors.length];
    item.append(dot,document.createTextNode(label + ' ' + format(accessor(samples[samples.length-1] ?? {}))));
    legend.append(item);
  });
  card.append(legend);
  const visibleValues = samples.flatMap(p => series.map(([,f]) => f(p))).filter(Number.isFinite);
  if (!visibleValues.length) {
    card.append(node('p','暂无有效数据 · 等待采样或 Agent 未提供此指标','chart-empty'));
    if (note) card.append(node('p',note,'chart-note'));
    return card;
  }
  const create = (tag, attrs = {}, value) => {
    const element = document.createElementNS('http://www.w3.org/2000/svg',tag);
    for (const [k,v] of Object.entries(attrs)) element.setAttribute(k,v);
    if (value !== undefined) element.textContent = value;
    return element;
  };
  const width=500, height=160;
  const start=historyNow()-Number(document.getElementById('range').value.slice(0,-1))*3600000;
  const end=historyNow();
  const maximum=visibleValues.reduce((m,v)=>Math.max(m,v),format===percent ? 100 : 1);
  const x=ms => 60 + (width-70)*(ms-start)/(end-start);
  const y=n => 130-110*n/maximum;
  const svg=create('svg',{viewBox:'0 0 500 160',role:'img','aria-label':title+' 动态趋势'});
  for (const fraction of [0,.5,1]) {
    svg.append(create('line',{x1:60,x2:490,y1:y(maximum*fraction),y2:y(maximum*fraction),class:'gridline'}));
    svg.append(create('text',{x:53,y:y(maximum*fraction)+4,'text-anchor':'end'},format(maximum*fraction)));
  }
  for (const [i,[label,accessor]] of series.entries()) {
    const sampleGap=intervalMS ? 1.8*intervalMS : Math.max(15000,1.8*(detail?.report_interval_ms||30000));
    const raw=samples.flatMap((p,j) => {
      const entry=[p.received_ms,accessor(p)];
      return j && p.received_ms-samples[j-1].received_ms>sampleGap ? [[p.received_ms,null],entry] : [entry];
    });
    // Preserve extrema, gaps and segment boundaries while bounding SVG complexity.
    const step=Math.max(1,Math.ceil(raw.length/180));
    const reduced=[];
    for (let n=0;n<raw.length;n+=step) {
      const chunk=raw.slice(n,n+step);
      if (chunk.some(([,v]) => !Number.isFinite(v))) { reduced.push(...chunk); continue; }
      let min=0,max=0;
      chunk.forEach(([,v],j) => {if(v<chunk[min][1])min=j;if(v>chunk[max][1])max=j;});
      for (const j of [...new Set([0,min,max,chunk.length-1])].sort((a,b)=>a-b)) reduced.push(chunk[j]);
    }
    let path='',previous=0;
    const gap=sampleGap;
    for (const [ms,value] of reduced) {
      if (!Number.isFinite(value)) {previous=0;continue;}
      const command=previous && ms-previous<=gap*step ? 'L' : 'M';
      if (command === 'M') svg.append(create('circle',{cx:x(ms),cy:y(value),r:1.8,fill:dashboardColors[i%dashboardColors.length]}));
      path+=command+x(ms).toFixed(1)+' '+y(value).toFixed(1)+' ';
      previous=ms;
    }
    const trace=create('path',{d:path,fill:'none',stroke:dashboardColors[i%dashboardColors.length],'stroke-width':2,'stroke-linejoin':'round'});
    trace.append(create('title',{},label));
    svg.append(trace);
  }
  for (const [t,anchor] of [[start,'start'],[end,'end']]) {
    svg.append(create('text',{x:x(t),y:153,'text-anchor':anchor},new Date(t).toLocaleTimeString([],{hour:'2-digit',minute:'2-digit'})));
  }
  card.append(svg);
  if (note) card.append(node('p',note,'chart-note'));
  return card;
}

function cpuMethodDescription(selection) {
  if (!selection) return '';
  const label = {time:'时间占用率',utility:'性能利用率'}[selection.actual] || '暂不可用';
  return label + ' · ' + (selection.source || '采集不可用') + ' · Windows ' + selection.windows_build +
    (selection.requested === 'auto' ? ' · 自动选择' : ' · 手动指定') +
    (selection.fallback ? ' · 已回退，首选计数器不可用' : '');
}

function renderDashboards() {
  if (!detail) return;
  const metrics = detail.metrics ?? {};
  syncDashboardOptions(metrics);
  const samples=dashboardData();
  const selection=dashboardWindow(metrics)?.cpu_selection;
  const isWindows=(liveInventory ?? detail.inventory)?.system?.id === 'windows' || !!selection;
  const peak=(group,field)=>p=>p.peaks?.[group]?.[field]?.max;
  const selectedCPU=p => selection && p.cpu_selection?.actual !== selection.actual ? null : p.cpu_percent;
  const cpuSeries=isWindows ? [['主指标',selectedCPU],['时间占用',p=>p.cpu_time_percent],['性能利用',p=>p.cpu_utility_percent]] :
    [['CPU',p=>p.cpu_percent],['iowait',p=>p.iowait_percent]];
  if(samples.some(p=>p.peaks?.system?.cpu_percent)) cpuSeries.push(['上报周期峰值',peak('system','cpu_percent')]);
  const disk=document.getElementById('dashboard-disk').value;
  const net=document.getElementById('dashboard-net').value;
  const rate=(key,field) => p => p.rates?.[key]?.[field];
  const named=(key,fields) => fields.map(([label,field])=>[label,rate(key,field)]);
  const plot=(title,series,format,note) => drawDashboardChart(title,series,samples,format,note);
  const device=diskLabel(disk)||'未提供';
  const latest=samples[samples.length-1];
  renderWindowComparison(liveMetrics?.metrics ?? metrics,net,disk);
  const averages=networkSegments(samples,net,document.getElementById('window').value);
  const averagePlots=[...averages].map(([ms,segments])=>drawDashboardChart(
    '网络分段均值 · '+(ms/1000)+' 秒 · '+net.split('/').pop(),
    [['接收',p=>p.rx_bytes],['发送',p=>p.tx_bytes]],segments,byteRate,
    '每点对应一个独立区间，按采集结束时间相对上报点定位。缺失区间留空。',ms));
  document.getElementById('dashboard-note').textContent =
    '图表仅使用已入库历史 · 每 5 秒检查更新 · 计算窗口 ' + (dashboardWindow(metrics)?.requested_ms/1000 || '—') +
    ' 秒 · Agent 上报周期 ' + (detail.report_interval_ms/1000 || '—') + ' 秒 · ' +
    (latest ? '最近历史点采集于 ' + date(latest.collected_at) : '等待首条历史上报；首次上报或预热时可能尚无有效速率') +
    (latest?.elapsed_ms ? ' · 实际窗口 ' + (latest.elapsed_ms/1000).toFixed(3) + ' 秒' : '') +
    (latest?.window_status && latest.window_status !== 'ok' ? ' · ' + ({insufficient_samples:'预热中',sampling_gap:'采样间隔异常，当前无有效速率',invalid_interval:'采样时间无效'}[latest.window_status] || latest.window_status) : '') +
    (latest?.sampling_gaps ? ' · 区间包含 ' + latest.sampling_gaps + ' 次采样间隔异常，短时峰值可能缺失' : '') +
    (latest?.network_averages_truncated ? ' · 本次网络均值已达数量上限，部分区间缺失' : '') +
    (detail.online ? '' : ' · 主机离线') + (selection ? ' · ' + cpuMethodDescription(selection) : '');
  document.getElementById('system-dashboard').replaceChildren(
    plot(isWindows ? 'CPU · Windows 统计口径' : 'CPU 与 I/O 等待',cpuSeries,percent,isWindows ? '主指标按版本及配置选择，展示范围 0–100%；原始性能利用率可超过 100%。Windows 未提供 Linux iowait。' : undefined),
    plot(isWindows ? '物理内存 / 提交内存 / 页面文件' : '内存与 Swap',isWindows ? [['物理内存',p=>p.memory_percent],['提交内存',p=>p.commit_percent],['页面文件',p=>p.pagefile_percent]] : [['内存',p=>p.memory_percent],['Swap',p=>p.swap_percent]],percent),
 ...(isWindows ? [plot('换页活动',[['读入页',rate('vm','pages_input')],['写出页',rate('vm','pages_output')]],scalar,'单位：页/秒。读入页也可能来自 DLL、可执行文件或映射文件，不能直接等同于 Linux swap-in。')] : []),
    plot('磁盘吞吐 · '+device,named(disk,[['读取','read_bytes'],['写入','write_bytes']]),byteRate),
    plot('磁盘忙碌时间 · '+device,[...named(disk,[['util','util_percent']]),['周期峰值',peak(disk,'util_percent')]],percent,isWindows ? '按 100 − % Idle Time 计算，范围 0–100%；物理磁盘与逻辑卷分别观察，不应重复汇总。请结合队列、延迟及吞吐判断瓶颈。' : undefined),
    plot('磁盘 IOPS · '+device,named(disk,[['读 IOPS','reads'],['写 IOPS','writes']]),scalar),
    plot('磁盘平均延迟 · '+device,named(disk,[['读 await','read_await_ms'],['写 await','write_await_ms']]),latency,'无 I/O 完成时 await 不显示，避免把缺失当作 0 ms。'),
    plot('磁盘平均队列 · '+device,named(disk,[['平均队列','avg_queue_depth']]),scalar),
    plot('网络吞吐 · '+(net.split('/').pop()||'未提供'),[...named(net,[['接收','rx_bytes'],['发送','tx_bytes']]),['接收峰值',peak(net,'rx_bytes')],['发送峰值',peak(net,'tx_bytes')]],byteRate),
    ...averagePlots,
    plot('网络错误 / 丢包 · '+(net.split('/').pop()||'未提供'),named(net,[['接收错误','rx_errors'],['发送错误','tx_errors'],['接收丢包','rx_drop'],['发送丢包','tx_drop']]),scalar,'单位：次/秒；数据缺失时不绘制。'),
  );
  renderGPUDashboard(metrics,samples);
  const service=document.getElementById('dashboard-service').value;
  const serviceValue=field => p=>p.services?.find(s=>s.key===service)?.[field];
  const name=document.getElementById('dashboard-service').selectedOptions[0]?.textContent||'未配置服务';
  document.getElementById('service-dashboard').replaceChildren(
    plot(name+' · CPU',[['CPU',rate(service,'cpu_percent')],['周期峰值',peak(service,'cpu_percent')]],percent,'服务 CPU 以单个逻辑核为 100%，多核服务可以超过 100%。'),
    plot(name+' · 内存',[['RSS / 工作集',serviceValue('rss_sum_bytes')],['cgroup',serviceValue('cgroup_memory_bytes')]],byte),
    plot(name+' · 磁盘 I/O',named(service,[['读取','read_bytes'],['写入','write_bytes']]),byteRate),
    plot(name+' · 进程数',[['进程数',serviceValue('process_count')]],scalar),
  );
  const process=document.getElementById('dashboard-process').value;
  const processValue=field=>p=>p.processes?.find(s=>s.key===process)?.[field];
  const processName=document.getElementById('dashboard-process').selectedOptions[0]?.textContent||'进程';
  document.getElementById('process-dashboard').replaceChildren(...(process ? [
    plot(processName+' · CPU',[['CPU',rate(process,'cpu_percent')]],percent,'按 PID 与启动标识跟踪；重启后的进程是新的监控对象。'),
    plot(processName+' · 内存',metrics.processes?.lifecycle_source === 'windows_process_snapshot' ? [['工作集',processValue('working_set_bytes')]] : [['RSS',processValue('rss_bytes')]],byte),
    plot(processName+' · 磁盘 I/O',named(process,[['读取','read_bytes'],['写入','write_bytes']]),byteRate),
 ...(isWindows ? [plot(processName+' · GPU',[['最忙引擎',rate(process,'gpu_percent')]],percent,'仅统计该进程，缺少有效基线时留空。'),plot(processName+' · GPU 内存',[['专用',p=>p.gauges?.[process]?.gpu_dedicated_used_bytes],['共享',p=>p.gauges?.[process]?.gpu_shared_used_bytes]],byte)] : []),
  ] : [node('p','选择一个已监控进程，可查看该进程的 CPU、内存及磁盘 I/O 趋势。','muted')]));
}

function pcieLinkLabel(device, maximum = false) {
  const speed=device[maximum ? 'pcie_max_speed_code' : 'pcie_current_speed_code'];
  const width=device[maximum ? 'pcie_max_width' : 'pcie_current_width'];
  const speeds={1:'2.5',2:'5',3:'8',4:'16',5:'32',6:'64'};
  return [speed ? (speeds[speed] ? speeds[speed]+' GT/s' : '速率编码 '+speed) : '',width ? 'x'+width : ''].filter(Boolean).join(' · ') || '未提供';
}

function renderHardwareDetails(hardware,metrics,primary) {
  const memory=metrics.memory_bytes ?? {};
  document.getElementById('virtual-memory-panel').hidden=detail.inventory?.system?.id!=='windows' && memory.commit_limit===undefined && memory.pagefile_total===undefined;
  const modules=hardware.memory_devices ?? [];
  const known=modules.filter(m=>typeof m.populated==='boolean');
  document.getElementById('memory-slots-note').textContent=(hardware.memory_slots_total ? '固件报告槽位总数 '+hardware.memory_slots_total : '槽位总数未提供') +
    (known.length ? ' · 已报告 '+known.filter(m=>m.populated).length+' 个已安装槽位，'+known.filter(m=>!m.populated).length+' 个空槽位' : '') + ' · 信息以固件实际填报为准';
  document.getElementById('virtual-memory-note').textContent='提交内存表示系统已承诺的内存额度，页面文件表示磁盘后备空间占用；二者不等同。未配置页面文件时不显示占用百分比。';
  const missing=['commit','pagefile','paging'].filter(k=>metrics.capabilities?.[k]?.state!=='ok');
  if (metrics.capabilities && missing.length) document.getElementById('virtual-memory-note').textContent+=' '+missing.map(k=>capabilityNames[k]+' · '+(capabilityStates[metrics.capabilities[k]?.state] ?? '版本不支持')).join(' / ');
  if (!metrics.capabilities && memory.commit_limit===undefined) document.getElementById('virtual-memory-note').textContent+=' 当前 Agent 未上报此指标和能力清单，请核对版本。';
  table('virtual-memory',['指标','已使用','上限 / 当前容量','峰值 / 峰值合计','使用率'],[
    ['提交内存',byte(memory.commit_used),byte(memory.commit_limit),byte(memory.commit_peak),percent(ratio(memory.commit_used,memory.commit_limit))],
    ['页面文件',byte(memory.pagefile_used),byte(memory.pagefile_total),byte(memory.pagefile_peak_sum),memory.pagefile_total===0 ? '未配置' : percent(ratio(memory.pagefile_used,memory.pagefile_total))],
  ]);
  table('page-files',['页面文件','当前容量','当前占用','占用峰值'],(metrics.page_files ?? []).map(p=>[p.name,byte(p.total_bytes),byte(p.used_bytes),byte(p.peak_bytes)]));
  const gpuRows=(hardware.gpus ?? []).map(g=>[g.name,g.source+' · '+g.key,byte(g.dedicated_video_memory_bytes),byte(g.shared_system_memory_limit_bytes),[...new Set((g.pci_candidates ?? []).map(p=>p.driver_version).filter(Boolean))].join(' / '),(g.pci_candidates ?? []).map(p=>[p.instance_id,p.location].filter(Boolean).join(' · ')).join('；')]);
  for (const [key,info] of Object.entries(metrics.gpu_info ?? {})) if (info.source==='nvidia_nvml') gpuRows.push([info.name ?? info.uuid,'NVML · '+info.uuid,byte(metrics.gauges?.[key]?.dedicated_total_bytes),'未提供','未提供',info.pci_bus_id ?? '未提供']);
  table('gpu-hardware',['GPU','来源 / 标识','专用显存容量','共享内存上限','驱动','PCI 位置候选'],gpuRows);
  table('pci-devices',['设备','实例 ID','位置 / 路径','当前链路','最大链路','驱动'],(hardware.pci_devices ?? []).map(p=>[
    p.description,p.instance_id,[p.location,...(Array.isArray(p.location_paths)?p.location_paths:[])].filter(Boolean).join(' · '),pcieLinkLabel(p),pcieLinkLabel(p,true),[p.driver_provider,p.driver_version].filter(Boolean).join(' · '),
  ]));
  table('pci-slots',['固件槽位','槽位类别','使用状态','段 / 总线 / 设备 / 功能'],(hardware.system_slots ?? []).map(p=>[
    p.designation,({6:'PCI',14:'PCI-X',165:'PCI Express',166:'PCIe x1',167:'PCIe x2',168:'PCIe x4',169:'PCIe x8',170:'PCIe x16'}[p.type_code] ?? '固件类型 '+p.type_code),({1:'其他',2:'未知',3:'空闲',4:'已使用',5:'不可用'}[p.usage_code] ?? '未提供'),p.bus===undefined || p.bus===255 ? '未提供' : [p.segment,p.bus,p.device,p.function].join(' / '),
  ]));
  const issues=[...Object.entries(detail.inventory?.issues ?? {}).map(([key,value])=>['配置清单',key,value]),...Object.entries(metrics.issues ?? {}).map(([key,value])=>['当前指标',key,value])];
  for (const [group,fields] of Object.entries(primary?.rate_issues ?? {})) for (const [field,value] of Object.entries(fields)) issues.push(['计算窗口',group+' / '+field,value]);
  table('collection-issues',['来源','指标','原因'],issues);
}

function gpuDashboardKeys(metrics,samples) {
  const keys=new Set(Object.keys(metrics.gpu_info ?? {}));
  for (const point of samples) {
    for (const key of Object.keys(point.gpu_info ?? {})) keys.add(key);
    for (const key of Object.keys(point.rates ?? {})) if (key.startsWith('gpu/')) keys.add(key);
  }
  return [...keys].sort();
}
function renderGPUDashboard(metrics,samples) {
  const cards=[];
  const hardware=detail.inventory?.hardware ?? {};
  for (const key of gpuDashboardKeys(metrics,samples)) {
    const info=metrics.gpu_info?.[key] ?? samples.slice().reverse().find(p=>p.gpu_info?.[key])?.gpu_info[key] ?? {};
    const name=info.name ?? hardware.gpus?.find(g=>g.key===info.adapter_key)?.name ?? key;
    const title=name+' · '+(info.pci_bus_id ? info.pci_bus_id+' · ' : '')+key.split('/').pop();
    const gauge=field=>p=>p.gauges?.[key]?.[field];
    const native=info.source==='nvidia_nvml';
    const plot=(heading,series,format,note)=>drawDashboardChart(title+' · '+heading,series,samples,format,note);
    const engines=[...new Set(samples.flatMap(p=>Object.keys(p.rates?.[key] ?? {}).filter(f=>f.startsWith('engine_'))))].sort();
    cards.push(plot('利用率',native ? [['GPU',gauge('gpu_percent')],['显存控制器',gauge('memory_controller_percent')]] : [['最忙引擎',p=>p.rates?.[key]?.busy_percent]],percent,native ? '来源 NVML；采用驱动内部采样窗口，不随页面所选计算窗口重新平均。' : '来源 Windows PDH；主指标取最忙引擎，按所选窗口计算。实例缺失或变化时留空，不将不同引擎直接相加。'));
    if (engines.length) cards.push(plot('引擎利用率',engines.map(field=>[field,p=>p.rates?.[key]?.[field]]),percent));
    cards.push(plot('显存',[['专用',gauge('dedicated_used_bytes')],['共享',gauge('shared_used_bytes')]],byte,'专用与共享分别展示；共享内存上限不是预先占用的物理内存。'));
    if (native) {
      cards.push(plot('温度',[['核心',gauge('temperature_celsius')]],value=>Number.isFinite(value)?scalar(value)+' °C':'—'));
      cards.push(plot('功耗',[['功耗',p=>Number.isFinite(gauge('power_milliwatts')(p))?gauge('power_milliwatts')(p)/1000:undefined]],value=>Number.isFinite(value)?scalar(value)+' W':'—'));
      cards.push(plot('频率',[['核心',gauge('graphics_clock_mhz')],['显存',gauge('memory_clock_mhz')]],value=>Number.isFinite(value)?scalar(value)+' MHz':'—'));
      cards.push(plot('风扇',[['转速比例',gauge('fan_percent')]],percent));
      cards.push(plot('PCIe 传输',[['发送',gauge('pcie_tx_kb_per_second')],['接收',gauge('pcie_rx_kb_per_second')]],value=>Number.isFinite(value)?scalar(value)+' KB/s':'—','来自 NVML 内部采样；保留厂商原生单位。'));
      cards.push(plot('ECC 累计',[['已纠正',gauge('ecc_corrected_total')],['未纠正',gauge('ecc_uncorrected_total')]],scalar,'累计次数，不是每秒速率；型号或驱动不支持时留空。'));
    }
  }
  document.getElementById('gpu-note').textContent=cards.length ? 'GPU 指标按设备及来源分别显示；缺失值不补零。NVML UUID 与 DXGI LUID 不强行合并，LUID 可能随重启变化。' : '未取得可用 GPU 性能实例；请查看硬件与指标采集状态。';
  document.getElementById('gpu-dashboard').replaceChildren(...cards);
}

const capabilityNames={cpu:'CPU',memory:'物理内存',disk:'磁盘 I/O',network:'网络',commit:'提交内存',pagefile:'页面文件',paging:'换页活动',process:'指定服务与进程',gpu:'GPU',hardware:'硬件清单',filesystem:'文件系统',swap:'Swap'};
const capabilityStates={ok:'正常',unsupported_version:'版本不支持',unsupported_os:'系统不支持',permission_denied:'权限不足',failed:'采集失败',not_configured:'未配置',warming_up:'等待预热',unavailable:'暂无有效数据'};
function renderAgentInfo(metrics) {
  const build=metrics.agent, caps=metrics.capabilities;
  const rows=Object.entries(caps ?? {});
  const problems=rows.filter(([,c])=>['permission_denied','failed','unavailable'].includes(c.state));
  document.getElementById('agent-build').textContent='Agent '+(build?.version ?? '版本未上报')+' · '+(caps?'采集能力 '+rows.length+' 项，异常 '+problems.length+' 项':'当前版本未上报能力清单，请核对 Agent 版本');
  document.getElementById('agent-meta').textContent=build ?
    [build.platform,'Git '+build.git_commit,'编译时间 '+(build.built_at==='unknown'?'未知':date(build.built_at)),'状态按基础采集窗口判断'].join(' · ') :
    '旧版 Agent 的采集能力未知。升级 Agent 后可查看逐项诊断。';
  table('agent-capabilities',['指标','状态','原因'],rows.map(([k,c])=>[capabilityNames[k] ?? k,capabilityStates[c.state] ?? c.state,c.reason || '—']));
}

// Use reported segments only. Align their relative age with the Server timeline.
function networkSegments(samples,key,selected) {
  const groups=new Map();
  for (const sample of samples) {
    const segments=sample.network_averages?.[key];
    if (!segments?.length) continue;
    const collected=Date.parse(sample.collected_at);
    if (!Number.isFinite(collected)) continue;
    for (const segment of segments) {
      const ms=segment.window_ms;
      if (!(ms>0) || (selected && ms!==Number(selected))) continue;
      const age=collected-segment.end_ms;
      if (!Number.isFinite(age) || age<0 || !(segment.elapsed_ms>0)) continue;
      if (!groups.has(ms)) groups.set(ms,[]);
      groups.get(ms).push({...segment,received_ms:sample.received_ms-age});
    }
  }
  return new Map([...groups].sort(([a],[b])=>a-b));
}

function renderWindowComparison(metrics,net,disk) {
  const windows=metrics.windows ?? [];
  const section=document.getElementById('window-comparison');
  section.hidden=windows.length<2;
  if (section.hidden) return;
  const service=document.getElementById('dashboard-service').value;
  const process=document.getElementById('dashboard-process').value;
  const labels=['窗口','主机 CPU','网络接收','网络发送','磁盘读取','磁盘写入','磁盘 util'];
  if (service) labels.push('服务 CPU');
  if (process) labels.push('进程 CPU');
  labels.push('采样状态');
  const rows=windows.map((w,i)=>{
    const rate=(key,field)=>w.rates?.[key]?.[field];
    const values=[(w.requested_ms/1000)+(i?' 秒滚动均值':' 秒基础值'),percent(w.cpu_percent?.cpu?.busy),
      byteRate(rate(net,'rx_bytes')),byteRate(rate(net,'tx_bytes')),byteRate(rate(disk,'read_bytes')),
      byteRate(rate(disk,'write_bytes')),percent(rate(disk,'util_percent'))];
    if (service) values.push(percent(rate(service,'cpu_percent')));
    if (process) values.push(percent(rate(process,'cpu_percent')));
    const issue = w.rate_issues?.[net] || w.rate_issues?.[disk];
    values.push(w.status==='insufficient_samples'?'等待预热':w.status!=='ok'?'窗口不可用':
      w.sampling_gaps?'采样有间隔':issue?'部分计数器不可用':'正常');
    return values;
  });
  document.getElementById('window-summary').textContent='截至 '+date(metrics.collected_at)+' · 各行使用同一采集终点。速率按累计增量和实际经过时间计算。';
  table('window-rates',labels,rows);
}
