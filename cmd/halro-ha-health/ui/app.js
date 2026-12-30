    // This monitor runs independently of the authenticated console.
    // Translate only authored text, never evidence, IDs or alert payloads.
    const language = (navigator.languages || [navigator.language]).find(value => /^(zh|en)(-|$)/i.test(value));
    const english = /^en/i.test(language || '');
    const locale = english ? 'en-US' : 'zh-CN';
    const tr = (zh, en) => english ? en : zh;
    if (english) {
      document.documentElement.lang = locale;
      for (const node of document.querySelectorAll('[data-en]')) node.firstChild.nodeValue = node.dataset.en;
      for (const node of document.querySelectorAll('[data-label-en]')) node.setAttribute('aria-label', node.dataset.labelEn);
    }
    const names = english
      ? {healthy:'Healthy',degraded:'Degraded',critical:'Critical',unknown:'Unknown'}
      : {healthy:'健康',degraded:'降级',critical:'危险',unknown:'未知'};
    const reasonText = {
      'client probe not observed':'客户端入口探针未观测到结果',
      'client Service probe not configured':'客户端服务探针未配置',
      'client Service reached a different cluster':'客户端服务路由到其他集群',
      'client Service returned a route without cluster identity':'客户端服务路由缺少集群身份',
      'client Service reached Primary':'客户端服务已到达主节点',
      'client Service probe transport unavailable':'客户端服务探针传输不可用',
      'client Service returned unexpected responses':'客户端服务返回非预期响应',
      'client Service returned only Replica routes within probe budget':'探针预算内仅到达副本节点',
      'conflicting observations for one member identity':'同一成员身份的观测互相矛盾',
      'member-reported identity differs from scrape inventory':'成员自报身份与采集清单不一致',
      'members report different incarnations':'成员自报的集群世代不一致',
      'a member promised a term below its current term':'成员的承诺任期低于当前任期',
      'a member reports invalid index ordering':'成员水位顺序不合法',
      'multiple members report Primary':'多个成员自报主节点',
      'unconfigured HA member observed':'观测到清单外 HA 成员',
      'a member promised a term above the observed Primary':'成员的承诺任期高于已观测主节点',
      'unconfigured HA member evidence is stale or incomplete':'清单外成员证据陈旧或不完整',
      'member coverage or identity is incomplete':'成员覆盖或身份不完整',
      'member role observation is incomplete':'成员角色观测不完整',
      'no member reports Primary':'没有成员自报主节点',
      'Primary term is missing':'主节点任期缺失',
      'member observed an incompatible peer':'成员观测到不兼容对端',
      'member reports maintenance, startup, or replication unavailability':'成员报告维护、启动或复制不可用',
      'member safety evidence is incomplete':'成员安全证据不完整',
      'member is awaiting a role decision':'成员正在等待角色裁决',
      'member HA signal inventory is incomplete':'成员 HA 信号清单不完整',
      'Replica applied index exceeds the observed Primary confirmed index':'副本节点应用水位超过已观测主节点确认水位',
      'one observed Primary and consistent member identities':'已观测到唯一主节点，成员身份一致',
      'Primary reports an internal replication block':'主节点报告内部复制阻断',
      'Primary confirmation evidence is incomplete':'主节点确认证据不完整',
      'Primary confirmation evidence is ambiguous':'主节点确认证据互相矛盾',
      'Primary has not completed startup adjudication':'主节点尚未完成启动裁决',
      'peer sessions were not observed':'未观测到对端会话',
      'peer session observation is missing':'对端会话观测缺失',
      'Primary has no authenticated Replica session':'主节点没有已认证的副本节点会话',
      'no recent required confirmation success observed':'近五分钟没有必需确认写成功证据',
      'Primary recently completed a required confirmation barrier':'主节点近期完成必需确认屏障',
      'Replica coverage is incomplete':'副本节点覆盖不完整',
      'Primary progress evidence is ambiguous':'主节点进度证据互相矛盾',
      'Replica progress evidence is incomplete':'副本节点进度证据不完整',
      'Primary confirmed index is missing':'主节点确认水位缺失',
      'no Replica role observed':'未观测到副本节点角色',
      'at least one Replica has an observed matching index':'至少一个副本节点的观测水位数值匹配',
      'no Replica has an observed matching index':'没有副本节点的观测水位数值匹配',
      'no health evidence':'没有健康证据',
      'authenticated ordering prefixes differ at the same index':'相同索引的认证 ordering 前缀不一致',
      'event archive member collection incomplete':'事件留存的成员采集不完整',
      'durable transition coverage incomplete':'持久迁移证据覆盖不完整',
      'current HA alerts unavailable':'当前 HA 告警不可读取',
    };
    const reasonPrefixes = [
      ['member machine status disagrees with fresh Metrics: ','机器状态与新鲜指标不一致：'],
      ['member health probe incomplete: ','成员健康探针不完整：'],
      ['member liveness probe failed: ','成员存活探针失败：'],
      ['Primary readiness probe failed: ','主节点就绪探针失败：'],
      ['member machine status incomplete: ','成员机器状态不完整：'],
      ['event archive unavailable: ','事件留存不可用：'],
      ['firing alert: ','正在触发的告警：'],
    ];
    function roleLabel(role) {
      if (role === 'primary') return tr('主节点', 'Primary');
      if (role === 'replica') return tr('副本节点', 'Replica');
      if (role === 'awaiting_decision') return tr('等待角色判定', 'Awaiting decision');
      return role;
    }
    function displayReason(reason) {
      if(!reason) return tr('无有效数据', 'No valid data');
      if(english) return reason;
      if(reasonText[reason]) return reasonText[reason];
      for(const [prefix,translation] of reasonPrefixes) {
        if(reason.startsWith(prefix)) return translation+reason.slice(prefix.length);
      }
      return reason;
    }
    const colors = ['#5cc8ff','#77e4ad','#ffcb78','#d4a6ff','#f482a5','#b7c7e7'];
    const byId = id => document.getElementById(id);
    function verifiedRunbookBase(value) {
      try {
        const url=new URL(value);
        return url.protocol==='https:'&&url.pathname==='/'&&!url.username&&!url.password&&!url.search&&!url.hash?url.href:'';
      } catch { return ''; }
    }
    const runbookBase=verifiedRunbookBase(document.body.dataset.runbookBase);
    if(runbookBase) {
      for(const link of document.querySelectorAll('.runbook-context')) {
        link.href=runbookBase+'docs/runbooks/ha-operations.md';link.hidden=false;
      }
      byId('runbook-path').hidden=true;
    }
    let currentMembers=[], currentStatuses=[], healthServerAt=NaN, healthRequestMono=NaN;
    function renderSignal(id, signal) {
      const card = byId(id), level = names[signal?.level] ? signal.level : 'unknown';
      card.className = 'card ' + level;
      card.querySelector('.status').textContent = names[level];
      card.querySelector('.reason').textContent = displayReason(signal?.reason);
    }
    function cell(row, value) { const td = document.createElement('td'); td.textContent = value == null || value === '' ? tr('未知', 'Unknown') : String(value); row.append(td); }
    function ageMs(member) {
      const sample=Date.parse(member?.sampled_at),elapsed=performance.now()-healthRequestMono;
      return [sample,healthServerAt,elapsed].every(Number.isFinite)&&elapsed>=0?healthServerAt-sample+elapsed:NaN;
    }
    function scrapeAligned(member) {
      const oldest=Date.parse(member?.sampled_at),up=Date.parse(member?.up_sampled_at),newest=Date.parse(member?.newest_sampled_at);
      return [oldest,up,newest].every(Number.isFinite)&&Math.abs(up-oldest)<=1000&&Math.abs(newest-up)<=1000;
    }
    function fresh(member) { const age=ageMs(member); return member?.up===true&&Number.isFinite(age)&&age>=0&&age<=30000&&scrapeAligned(member); }
    function observation(member) {
      if(member?.up===false) return tr('失败', 'Failed');
      const age=ageMs(member);
      if(member?.up!==true||!Number.isFinite(age)||age<0||age>30000) return tr('缺失/陈旧', 'Missing or stale');
      return !scrapeAligned(member)?tr('本轮指标缺报', 'Missing metrics this cycle'):member.conflicted?tr('矛盾', 'Conflicting'):tr('新鲜', 'Fresh');
    }
    function flag(value) { return value == null ? tr('未知', 'Unknown') : value ? tr('是', 'Yes') : tr('否', 'No'); }
    function difference(a,b) { return Number.isSafeInteger(a)&&Number.isSafeInteger(b)?a-b:null; }
    function missingHASignals(member) {
      const missing=[];
      for(const [field,label] of [['maintenance',tr('维护', 'Maintenance')],['startup_ready',tr('启动裁决', 'Startup decision')],['replication_unavailable',tr('复制阻断', 'Replication block')]]) {
        if(member[field]==null) missing.push(label);
      }
      for(const reason of ['schema','key_challenge','spki']) {
        if(member.incompatible_reasons?.[reason]==null) missing.push(tr('不兼容原因 ', 'Incompatibility reason ')+reason);
      }
      for(const other of currentMembers) {
        if(other.instance!==member.instance&&member.peers?.[other.instance]==null) missing.push('Peer '+other.instance);
      }
      return missing.length?missing.join(tr('；', '; ')):tr('无', 'None');
    }
    function showDetail(member) {
      const machine=currentStatuses.find(status=>status.node_id===member.instance);
      byId('detail-title').textContent=tr('节点详情 · ', 'Node details · ')+member.instance;
      const list=byId('detail-list');list.replaceChildren();
      const add=(label,value)=>{const term=document.createElement('dt'),description=document.createElement('dd');term.textContent=label;description.textContent=value == null || value === ''?tr('未知', 'Unknown'):String(value);list.append(term,description);};
      add(tr('指标来源', 'Metrics source'),'Prometheus /metrics');add(tr('指标采集状态', 'Metrics collection'),observation(member));add(tr('最早指标观测', 'Oldest observation'),member.sampled_at?new Date(member.sampled_at).toLocaleString(locale):null);
      add(tr('本轮 up 观测', 'Current up observation'),member.up_sampled_at?new Date(member.up_sampled_at).toLocaleString(locale):null);
      add(tr('最晚指标观测', 'Newest observation'),member.newest_sampled_at?new Date(member.newest_sampled_at).toLocaleString(locale):null);
      add(tr('机器状态采集', 'Machine status collection'),machine?(machine.error?tr('未知：', 'Unknown: ')+machine.error:tr('成功', 'Successful')):tr('未配置', 'Not configured'));
      add(tr('逐节点 HTTP live', 'Node HTTP live'),machine?flag(machine.health_live):null);
      add(tr('逐节点 HTTP ready', 'Node HTTP ready'),machine?flag(machine.health_ready):null);
      add(tr('逐节点健康探针异常', 'Node health probe failure'),machine?.health_probe_error);
      if(machine&&!machine.error){add(tr('状态采集时间', 'Status collected at'),new Date(machine.sampled_at).toLocaleString(locale));add(tr('认证状态角色 / 任期', 'Authenticated role / term'),roleLabel(machine.role)+' / '+machine.term);add(tr('元数据投影', 'Metadata projection'),machine.projection?JSON.stringify(machine.projection):null);}
      if(machine?.live_transitions){add(tr('本进程迁移记录', 'Process transitions'),`${machine.live_transitions.events?.length||0}${tr(' 条 · 已淘汰 ', ' events · ')}${machine.live_transitions.dropped||0}${tr(' 条 · 发布器启动 ', ' evicted · publisher started ')}${new Date(machine.live_transitions.publisher_started_at).toLocaleString(locale)}`);}
      if(machine?.availability_transitions){add(tr('主节点可用性事件', 'Primary availability events'),`${machine.availability_transitions.current} · ${machine.availability_transitions.events?.length||0}${tr(' 条 · 已淘汰 ', ' events · ')}${machine.availability_transitions.dropped||0}${tr(' 条', ' evicted')}`);}
      if(machine?.prefix_digest) add(tr('认证前缀摘要', 'Authenticated prefix digest'),`index ${machine.prefix_digest.index} · last frame term ${machine.prefix_digest.last_frame_term} · SHA-256 ${machine.prefix_digest.ordering_head_sha256}`);
      add(tr('自报集群 ID', 'Reported cluster ID'),member.cluster_id);add(tr('自报节点 ID', 'Reported node ID'),member.node_id);
      add(tr('角色', 'Role'),roleLabel(member.role));add(tr('集群世代', 'Incarnation'),member.incarnation);add(tr('任期', 'Term'),member.term);add(tr('承诺任期', 'Promised term'),member.promised_term);
      add(tr('持久 / 确认 / 应用', 'Durable / confirmed / applied'),[(member.durable??tr('未知', 'Unknown')),(member.confirmed??tr('未知', 'Unknown')),(member.applied??tr('未知', 'Unknown'))].join(' / '));
      add(tr('启动裁决完成', 'Startup decision complete'),flag(member.startup_ready));
      add(tr('复制内部阻断', 'Internal replication block'),flag(member.replication_unavailable));
      add(tr('维护状态', 'Maintenance status'),flag(member.maintenance));add(tr('曾观测不兼容', 'Past incompatibility'),flag(member.incompatible));add(tr('矛盾序列', 'Conflicting series'),flag(member.conflicted));
      add(tr('HA 指标缺报', 'Missing HA metrics'),missingHASignals(member));
      add(tr('认证对端会话', 'Authenticated peer sessions'),member.peers?Object.entries(member.peers).map(([peer,connected])=>peer+': '+(connected==null?tr('未知', 'Unknown'):connected?tr('已连接', 'Connected'):tr('断开', 'Disconnected'))).join(tr('；', '; '))||tr('无', 'None'):null);
      byId('node-detail').showModal();
    }
    function renderTopology(members) {
      const topology=byId('topology');topology.replaceChildren();
      const primaries=(members||[]).filter(m=>fresh(m)&&m.role==='primary'&&!m.conflicted);
      const primary=primaries.length===1?primaries[0]:null;
      for(const m of members||[]) {
        const node=document.createElement('article');node.className='topology-node '+(m.up===false?'down':!fresh(m)?'stale':m.conflicted?'unknown':m.role==='primary'?'primary':'');
        const name=document.createElement('strong');name.textContent=m.instance;node.append(name);
        const role=document.createElement('small');role.textContent=(roleLabel(m.role)||tr('角色未知', 'Unknown role'))+' · '+observation(m);node.append(role);
        const link=document.createElement('small');
        link.textContent=!fresh(m)?tr('认证连接：当前未观测', 'No authenticated connections observed'):m.role==='primary'?tr('到副本节点的会话见下表', 'See replica sessions below'):primary?.peers?.[m.instance]===true?tr('主节点 → 本节点：已认证', 'Primary → this node: authenticated'):primary?.peers?.[m.instance]===false?tr('主节点 → 本节点：未连接', 'Primary → this node: disconnected'):tr('主节点 → 本节点：未知', 'Primary → this node: unknown');
        node.append(link);topology.append(node);
      }
      byId('topology-note').textContent=primary?tr('唯一性由“安全一致性”卡判定；这里的箭头不证明应用水位或提升资格。', 'See the consistency and safety card for uniqueness. Arrows cannot establish applied indexes or eligibility for promotion.'):tr('没有可据以绘制连接的主节点观测。', 'No primary observation available for the connection diagram.');
    }
    function renderNodes(members) {
      const tbody = byId('nodes'); tbody.replaceChildren();
      const primaries=(members||[]).filter(m=>fresh(m)&&m.role==='primary'&&!m.conflicted);
      const primary=primaries.length===1?primaries[0]:null;
      const ordered=[...(members||[])];
      const sort=byId('node-sort').value;
      ordered.sort((a,b)=>{
        if(sort==='role') return (a.role==='primary'?0:1)-(b.role==='primary'?0:1)||a.instance.localeCompare(b.instance);
        if(sort==='freshness') return observation(a).localeCompare(observation(b),locale)||a.instance.localeCompare(b.instance);
        if(sort==='backlog') return (difference(b.durable,b.applied)??-1)-(difference(a.durable,a.applied)??-1)||a.instance.localeCompare(b.instance);
        return a.instance.localeCompare(b.instance);
      });
      for (const m of ordered) {
        const row = document.createElement('tr');
        const nameCell=document.createElement('td'),button=document.createElement('button');button.type='button';button.className='node-button';button.textContent=m.instance;button.addEventListener('click',()=>showDetail(m));nameCell.append(button);row.append(nameCell);
        const machine=currentStatuses.find(status=>status.node_id===m.instance);
        const pageElapsed=performance.now()-healthRequestMono;
        const pageCurrent=Number.isFinite(healthServerAt)&&Number.isFinite(pageElapsed)&&pageElapsed>=0&&pageElapsed<=30000;
        cell(row,observation(m));cell(row,!pageCurrent?tr('状态陈旧', 'Stale status'):machine?(machine.error?tr('未知：', 'Unknown: ')+machine.error:machine.health_probe_error?tr('状态成功；健康探针异常：', 'Status available. Health probe failure: ')+machine.health_probe_error:tr('成功', 'Successful')):tr('未配置', 'Not configured'));
        cell(row,pageCurrent&&machine?flag(machine.health_live):null);cell(row,pageCurrent&&machine?flag(machine.health_ready):null);
        cell(row,roleLabel(m.role));cell(row,m.incarnation);
        cell(row,(m.term ?? tr('未知', 'Unknown')) + ' / ' + (m.promised_term ?? tr('未知', 'Unknown')));
        cell(row,m.durable); cell(row,m.confirmed); cell(row,m.applied);
        cell(row,fresh(m)?difference(m.durable,m.confirmed):null);
        cell(row,fresh(m)?difference(m.durable,m.applied):null);
        cell(row,fresh(m)?difference(m.confirmed,m.applied):null);
        const comparable=m.role==='replica'&&primary&&fresh(m)&&primary.incarnation===m.incarnation&&primary.term===m.term&&Math.abs(Date.parse(primary.sampled_at)-Date.parse(m.sampled_at))<=30000;
        cell(row,comparable?difference(primary.confirmed,m.applied):null);
        cell(row,flag(m.startup_ready));cell(row,flag(m.replication_unavailable));cell(row,flag(m.incompatible));
        cell(row,!fresh(m)?tr('未知（指标陈旧）', 'Unknown (stale metrics)'):m.peers?Object.entries(m.peers).map(([peer,connected])=>peer+':'+(connected==null?tr('未知', 'Unknown'):connected?tr('已连接', 'Connected'):tr('断开', 'Disconnected'))).join('，')||tr('无', 'None'):tr('未知', 'Unknown'));
        cell(row,flag(m.maintenance));
        cell(row,m.sampled_at ? new Date(m.sampled_at).toLocaleString(locale) : tr('未知', 'Unknown')); tbody.append(row);
      }
    }
    function renderAlerts(alerts) {
      const tbody=byId('alerts');tbody.replaceChildren();
      if(alerts===null) { const row=document.createElement('tr');cell(row,tr('当前告警查询失败', 'Current alert query failed'));tbody.append(row);return; }
      if(!alerts?.length) { const row=document.createElement('tr');cell(row,tr('无当前 HA 告警', 'No current HA alerts'));tbody.append(row);return; }
      for(const a of alerts) {
        const row=document.createElement('tr'),name=document.createElement('td'),button=document.createElement('button');
        button.type='button';button.className='node-button';button.textContent=a.name;
        button.addEventListener('click',()=>showAlertDetail(a));name.append(button);row.append(name);
        cell(row,a.severity);cell(row,a.instance||tr('集群', 'Cluster'));cell(row,a.state);
        cell(row,a.started?new Date(a.started).toLocaleString(locale):tr('未知', 'Unknown'));cell(row,a.summary);
        const runbook=document.createElement('td');
        if(runbookBase&&/^\/docs\/observability\/operations-runbook\.md#[a-z0-9-]+$/.test(a.runbook||'')) {
          const link=document.createElement('a');link.href=runbookBase+a.runbook.slice(1);link.textContent=tr('查看处置', 'View response guide');runbook.append(link);
        } else runbook.textContent=a.runbook||tr('未提供', 'Unavailable');
        row.append(runbook);tbody.append(row);
      }
    }
    let alertDetailGeneration=0;
    async function showAlertDetail(alert) {
      const generation=++alertDetailGeneration,dialog=byId('alert-detail'),list=byId('alert-detail-list');
      byId('alert-detail-title').textContent=tr('告警证据 · ', 'Alert evidence · ')+alert.name;
      list.replaceChildren();
      const add=(label,value,formula=false)=>{
        const term=document.createElement('dt'),description=document.createElement('dd');
        term.textContent=label;description.textContent=value==null||value===''?tr('未知', 'Unknown'):String(value);
        if(formula) description.style.whiteSpace='pre-wrap';
        list.append(term,description);return description;
      };
      add(tr('告警状态 / 级别', 'Alert state / severity'),(alert.state||tr('未知', 'Unknown'))+' / '+(alert.severity||tr('未知', 'Unknown')));
      add(tr('影响节点', 'Affected node'),alert.instance||tr('集群范围，按表达式核对', 'Cluster-wide. Check the expression.'));
      add(tr('活动开始', 'Started at'),alert.started?new Date(alert.started).toLocaleString(locale):tr('未知', 'Unknown'));
      add(tr('规则结果值', 'Rule result'),alert.value||tr('未提供；不是原始指标样本', 'Unavailable. This field represents a rule result.'));
      add(tr('摘要', 'Summary'),alert.summary);
      const observed=alert.instance?currentMembers.filter(member=>member.instance===alert.instance):currentMembers;
      if(!observed.length) add(tr('最近成员观测', 'Latest member observation'),tr('当前页无对应成员样本', 'No matching member samples on this page'));
      for(const member of observed) {
        add(tr('成员 ', 'Member ')+member.instance+tr(' 最近观测', ' · latest observation'),`${observation(member)} · ${member.sampled_at||tr('时间未知', 'Unknown time')} · ${member.role||tr('角色未知', 'Unknown role')} · incarnation ${member.incarnation||tr('未知', 'Unknown')} · term ${member.term??tr('未知', 'Unknown')} · durable/confirmed/applied ${member.durable??tr('未知', 'Unknown')}/${member.confirmed??tr('未知', 'Unknown')}/${member.applied??tr('未知', 'Unknown')}`);
      }
      const ruleStatus=add(tr('当前加载规则', 'Currently loaded rule'),tr('正在查询 Prometheus', 'Querying Prometheus'));
      if(!dialog.open) dialog.showModal();
      const rule=await readJSON('/api/alert-rule?name='+encodeURIComponent(alert.name));
      if(generation!==alertDetailGeneration||!dialog.open) return;
      ruleStatus.textContent=rule?.status==='available'?tr('已读取', 'Loaded'):rule?.status==='ambiguous'?tr('同名规则不唯一', 'Multiple rules with the same name'):rule?.status==='missing'?tr('未找到规则', 'Rule not found'):rule?.status==='invalid'?tr('规则内容无效', 'Invalid rule'):tr('规则查询失败', 'Rule query failed');
      if(rule?.status==='available') {
        add(tr('触发表达式（当前加载）', 'Trigger expression (currently loaded)'),rule.query,true);
        add(tr('持续条件 for', 'Required duration (for)'),Number.isFinite(rule.for_seconds)?rule.for_seconds+tr(' 秒', ' seconds'):tr('未知', 'Unknown'));
        add(tr('规则健康', 'Rule health'),rule.health||tr('未提供', 'Unavailable'));
        add(tr('最近规则求值', 'Last rule evaluation'),rule.last_evaluation||tr('未提供', 'Unavailable'));
      }
    }
    function renderAlertHistory(series) {
      const tbody=byId('alert-history');tbody.replaceChildren();
      if(series===null) { const row=document.createElement('tr');cell(row,tr('历史查询失败', 'History query failed'));tbody.append(row);return; }
      const episodes=[];
      for(const item of series||[]) {
        if(item.metric?.__name__!=='ALERTS') continue;
        let episode=null;
        for(const [rawTime,rawValue] of item.values||[]) {
          const time=Number(rawTime),value=Number(rawValue);
          if(!Number.isFinite(time)||value!==1) continue;
          if(!episode||time-episode.last>45) {
            episode={name:item.metric.alertname,instance:item.metric.instance||tr('集群', 'Cluster'),severity:item.metric.severity,first:time,last:time,count:0};episodes.push(episode);
          }
          episode.last=time;episode.count++;
        }
      }
      episodes.sort((a,b)=>b.last-a.last);
      if(!episodes.length) { const row=document.createElement('tr');cell(row,tr('所选时间窗无可用告警采样', 'No alert samples available in this window'));tbody.append(row);return; }
      for(const episode of episodes.slice(0,100)) {
        const row=document.createElement('tr');cell(row,episode.name);cell(row,episode.instance);cell(row,episode.severity);
        cell(row,new Date(episode.first*1000).toLocaleString(locale));cell(row,new Date(episode.last*1000).toLocaleString(locale));cell(row,episode.count);tbody.append(row);
      }
    }
    function renderEvents(events) {
      const tbody=byId('sampled-events');tbody.replaceChildren();
      if(events===null) { const row=document.createElement('tr');cell(row,tr('历史查询失败', 'History query failed'));tbody.append(row);return; }
      if(!events?.length) { const row=document.createElement('tr');cell(row,tr('所选时间窗无可判定的相邻采样变化', 'No comparable changes in adjacent samples'));tbody.append(row);return; }
      const kinds={role:tr('角色', 'Role'),term:tr('任期', 'Term'),incarnation:tr('集群世代', 'Incarnation'),replication_phase:tr('复制阶段', 'Replication stage'),maintenance:tr('维护', 'Maintenance'),peer_session:tr('认证会话', 'Authenticated session')};
      for(const event of events) {
        const row=document.createElement('tr');cell(row,event.instance);cell(row,kinds[event.kind]||event.kind);
        cell(row,event.peer||'—');cell(row,event.from);cell(row,event.to);cell(row,event.previous_seen?new Date(event.previous_seen).toLocaleString(locale):tr('未知', 'Unknown'));
        cell(row,event.first_seen?new Date(event.first_seen).toLocaleString(locale):tr('未知', 'Unknown'));tbody.append(row);
      }
    }
    function renderLiveTransitions(statuses) {
      const tbody=byId('live-transitions');tbody.replaceChildren();
      const summary=byId('live-transition-summary');
      const all=[];let available=0,dropped=0;
      for(const status of statuses||[]) {
        const history=status.error?'':status.live_transitions;
        if(!history) continue;
        available++;dropped+=history.dropped||0;
        for(const event of history.events||[]) all.push({node:status.node_id,event});
      }
      all.sort((a,b)=>Date.parse(b.event.at)-Date.parse(a.event.at));
      summary.textContent=`${tr('机器状态事件覆盖 ', 'Machine status events cover ')}${available}/${statuses?.length||0}${tr(' 个节点；各进程内已淘汰 ', ' nodes. Process buffers evicted ')}${dropped}${tr(' 条。重启前历史未保留，离线提升可能只在重启后的状态中出现。', ' events. Pre-restart history is unavailable. Offline promotion may appear only in the new state.')}`;
      if(!all.length){const row=document.createElement('tr');cell(row,available?tr('所采集进程暂无迁移记录', 'No transitions in the observed processes'):tr('真实迁移事件未观测', 'No transition events observed'));tbody.append(row);return;}
      for(const {node,event} of all.slice(0,200)) {
        const row=document.createElement('tr');cell(row,node);cell(row,event.kind);
        cell(row,`${event.from_role} / term ${event.from_term} / promise ${event.from_promised_term}`);
        cell(row,`${event.to_role} / term ${event.to_term} / promise ${event.to_promised_term}`);
        cell(row,new Date(event.at).toLocaleString(locale));cell(row,event.sequence);tbody.append(row);
      }
    }
    function renderAvailabilityTransitions(statuses) {
      const tbody=byId('availability-transitions');tbody.replaceChildren();
      const all=[];let available=0,dropped=0;
      for(const status of statuses||[]) {
        const history=status.error?'':status.availability_transitions;
        if(!history) continue;
        available++;dropped+=history.dropped||0;
        for(const event of history.events||[]) all.push({node:status.node_id,event});
      }
      all.sort((a,b)=>Date.parse(b.event.at)-Date.parse(a.event.at));
      byId('availability-transition-summary').textContent=`${tr('主节点协调器事件来源 ', '')}${available}${tr(' 个；各进程内已淘汰 ', ' primary coordinator sources. Process buffers evicted ')}${dropped}${tr(' 条。副本节点不导出主节点确认能力事件；进程重启前的变化不在此表。', ' events. Replicas do not report primary confirmation capacity. Changes before restart are excluded.')}`;
      if(!all.length){const row=document.createElement('tr');cell(row,available?tr('所采集进程暂无可用性切换', 'No availability changes in the observed processes'):tr('可用性边界事件未观测', 'No availability changes observed'));tbody.append(row);return;}
      for(const {node,event} of all.slice(0,200)) {
        const row=document.createElement('tr');cell(row,node);cell(row,event.from);cell(row,event.to);cell(row,event.reason);
        cell(row,new Date(event.at).toLocaleString(locale));cell(row,event.sequence);tbody.append(row);
      }
    }
    function renderReplicaStages(statuses) {
      const tbody=byId('replica-stage-transitions');tbody.replaceChildren();
      const all=[];let available=0,dropped=0;
      for(const status of statuses||[]) {
        const history=status.error?'':status.replica_stage_transitions;
        if(!history) continue;
        available++;dropped+=history.dropped||0;
        for(const event of history.events||[]) all.push({node:status.node_id,event});
      }
      all.sort((a,b)=>Date.parse(b.event.at)-Date.parse(a.event.at));
      byId('replica-stage-summary').textContent=`${tr('副本节点阶段来源 ', '')}${available}${tr(' 个；各进程内已淘汰 ', ' replica stage sources. Process buffers evicted ')}${dropped}${tr(' 条。只记录失败/恢复边界，无事件不证明阶段健康；目标索引不是持久水位。', ' events. Only failure and recovery boundaries are recorded. Silence cannot establish health. The target index is not the durable index.')}`;
      if(!all.length){const row=document.createElement('tr');cell(row,available?tr('所采集副本节点暂无失败/恢复边界', 'No failure or recovery changes in observed replicas'):tr('副本节点阶段事件未观测', 'No replica stage events observed'));tbody.append(row);return;}
      for(const {node,event} of all.slice(0,200)) {
        const row=document.createElement('tr');cell(row,node);cell(row,event.stage==='receive'?tr('接收', 'Receive'):tr('应用', 'Apply'));cell(row,event.from);cell(row,event.to);
        cell(row,event.reason);cell(row,event.target_index);cell(row,new Date(event.at).toLocaleString(locale));tbody.append(row);
      }
    }
    function renderEventArchive(archive) {
      const tbody=byId('event-archive');tbody.replaceChildren();
      const summary=byId('archive-summary');
      if(!archive) {
        summary.textContent=tr('本次留存查询失败，无法判断事件文件状态。', 'Retention query failed. Event file status is unknown.');
        const row=document.createElement('tr');cell(row,tr('查询失败', 'Query failed'));tbody.append(row);return;
      }
      if(archive.status==='not_configured') {
        summary.textContent=tr('独立事件留存未配置；本进程事件仅在成员内存环中可见。', 'Independent retention is not configured. Events are visible only in member process ring buffers.');
        const row=document.createElement('tr');cell(row,tr('未配置', 'Not configured'));tbody.append(row);return;
      }
      const status={ok:tr('文件写入正常', 'File writes healthy'),partial:tr('成员采集不完整', 'Incomplete collection'),stale:tr('采集陈旧', 'Stale collection'),journal_write_failed:tr('文件写入失败', 'File write failed')}[archive.status]||tr('未知', 'Unknown');
      const failures=archive.collection_errors?.length?`${tr('；本轮成员采集失败：', '. Member collection failed for ')}${archive.collection_errors.join(tr('、', ', '))}`:'';
      summary.textContent=`${tr('留存状态：', 'Retention · ')}${status}${tr('；最近采集 ', '. Last collection ')}${archive.polled_at?new Date(archive.polled_at).toLocaleString(locale):tr('尚无', 'None yet')}${failures}${tr('；容量淘汰 ', '. Capacity evictions · ')}${archive.retention_dropped||0}${tr(' 条。缺口标记表示无法证明事件完整性；本文件也不是 HA 审计日志。', '. Gaps prevent verification of completeness. This file is separate from the HA audit log.')}`;
      const labels={initial_observation:tr('首次观测：此前历史未知', 'First observation. Earlier history is unknown.'),source_changed:tr('事件源实例变化：间隔期间未知', 'Event source changed. The interval is unknown.'),incarnation_changed:tr('集群世代变化：前后证据分离', 'Incarnation changed. Evidence is split across incarnations.'),collection_failed:tr('采集失败：故障期间未知', 'Collection failed. The outage interval is unknown.'),collection_resumed:tr('首次恢复观测：故障期间仍未知', 'First observation after recovery. The outage interval remains unknown.'),ring_history_missing:tr('内存环已淘汰：事件缺失', 'Ring buffer eviction. Events are missing.'),sequence_regressed:tr('同一事件源序号倒退：来源异常', 'Sequence regressed for the same source. Check the source.')};
      const records=(archive.records||[]).slice(-100).reverse();
      if(!records.length){const row=document.createElement('tr');cell(row,tr('尚无留存事件', 'No retained events'));tbody.append(row);return;}
      for(const record of records) {
        const row=document.createElement('tr'), event=record.live||record.availability||record.replica_stage;
        const source={state_publisher:tr('状态发布', 'State publisher'),primary_coordinator:tr('主节点协调器', 'Primary coordinator'),replica_stage:tr('副本节点阶段', 'Replica stage')};
        cell(row,record.node_id);cell(row,record.incarnation||tr('未知', 'Unknown'));cell(row,source[record.source]||record.source);
        cell(row,record.gap?tr('缺口', 'Gap'):record.live?tr('迁移', 'Transition'):record.replica_stage?tr('阶段', 'Stage'):tr('可用性', 'Availability'));
        cell(row,record.gap?(labels[record.gap]||record.gap):record.live?
          `${event.kind}: ${event.from_role} / ${event.from_term} → ${event.to_role} / ${event.to_term}`:
          record.replica_stage?`${event.stage}: ${event.from} → ${event.to} (${event.reason}, index ${event.target_index})`:
          `${event.from} → ${event.to} (${event.reason})`);
        cell(row,event?.at?new Date(event.at).toLocaleString(locale):tr('未知', 'Unknown'));
        cell(row,new Date(record.observed_at).toLocaleString(locale));tbody.append(row);
      }
    }
    function renderDurableArchive(archive) {
      const tbody=byId('durable-archive');tbody.replaceChildren();
      const eventsBody=byId('durable-events');eventsBody.replaceChildren();
      const summary=byId('durable-archive-summary');
      if(!archive) { summary.textContent=tr('分页证据查询失败，覆盖未知。', 'Evidence query failed. Coverage is unknown.');const row=document.createElement('tr');cell(row,tr('查询失败', 'Query failed'));tbody.append(row);return; }
      if(archive.status==='not_configured') { summary.textContent=tr('持久迁移证据采集未配置，不能声明跨重启角色迁移链完整。', 'Durable transition collection is not configured. Coverage across restarts cannot be established.');const row=document.createElement('tr');cell(row,tr('未配置', 'Not configured'));tbody.append(row);return; }
      const labels={caught_up:tr('已追到观测头部', 'Caught up to observed head'),catching_up:tr('追赶中', 'Catching up'),not_started:tr('尚未采到基线', 'Baseline pending'),stale:tr('采集陈旧', 'Stale collection'),unavailable:tr('来源不可用', 'Source unavailable'),journal_full:tr('文件已满', 'File full'),journal_write_failed:tr('文件写入失败', 'File write failed')};
      const failures={journal_changed_requires_reconciliation:tr('成员日志已更换，旧链待核验交接；请保留采集器文件和旧成员数据', 'Member journal changed. Verify the old chain before handoff. Preserve collector files and old member data.')};
      const storage=Number.isFinite(archive.storage_bytes)?`${(archive.storage_bytes/1048576).toFixed(2)} MiB`:tr('未知', 'Unknown');
      const manifest=Number.isFinite(archive.manifest_bytes)?`${(archive.manifest_bytes/4194304*100).toFixed(1)}%`:tr('未知', 'Unknown');
      summary.textContent=`${tr('覆盖状态：', 'Coverage · ')}${archive.status==='caught_up'?tr('全部成员最近一次采集已追到各自提交点', 'All members reached their observed commit points in the last collection'):tr('不完整', 'Incomplete')}${tr('。本地证据 ', '. Local evidence includes ')}${archive.closed_segments??0}${tr(' 个已关闭段，共 ', ' closed segments totaling ')}${storage}${tr('；当前清单占单文件上限 ', '. The manifest uses ')}${manifest}${tr('。仍需外部归档与容量监控。旧版本不可用，传统迁移基线之前的事件未知；此处不证明隔离、法定人数或客户端恢复。', ' of the single-file limit. External archiving and capacity monitoring remain necessary. Older versions are unavailable. Events before the legacy migration baseline are unknown. This cannot establish fencing, quorum or client recovery.')}`;
      for(const member of archive.members||[]) {
        const row=document.createElement('tr');
        cell(row,member.node_id);cell(row,member.incarnation||tr('未观测', 'Unobserved'));cell(row,member.baseline_kind==='legacy_baseline'?tr('传统迁移基线（此前未知）', 'Legacy migration (earlier events unknown)'):member.baseline_kind==='initial_state'?tr('初始状态', 'Initial state'):tr('未观测', 'Unobserved'));
        cell(row,labels[member.status]||member.status);cell(row,member.stored_sequence);cell(row,member.observed_head);cell(row,member.events_retained);
        cell(row,member.observed_at?new Date(member.observed_at).toLocaleString(locale):tr('未观测', 'Unobserved'));cell(row,failures[member.failure]||member.failure||'—');tbody.append(row);
      }
      const events=(archive.members||[]).flatMap(member=>(member.recent_events||[]).map(event=>({node:member.node_id,incarnation:member.incarnation,event})));
      events.sort((a,b)=>Date.parse(b.event.at)-Date.parse(a.event.at));
      if(!events.length) { const row=document.createElement('tr');cell(row,tr('无已留存迁移事件', 'No retained transitions'));eventsBody.append(row); }
      for(const {node,incarnation,event} of events) {
        const row=document.createElement('tr');cell(row,node);cell(row,incarnation);cell(row,event.kind);
        cell(row,`${event.from_role} / ${event.from_term} / ${event.from_promised_term}`);
        cell(row,`${event.to_role} / ${event.to_term} / ${event.to_promised_term}`);
        cell(row,new Date(event.at).toLocaleString(locale));cell(row,event.sequence);eventsBody.append(row);
      }
    }
    function renderStageLatencies(members, values) {
      const tbody=byId('stage-latencies');tbody.replaceChildren();
      const labels=['durable_to_confirm','sink_persist','apply_batch'];
      for(const member of members||[]) {
        const row=document.createElement('tr');cell(row,member.instance);
        for(const stage of labels) {
          const applicable=stage==='durable_to_confirm'?member.role==='primary':member.role==='replica';
          const item=values?.find(value=>value.instance===member.instance&&value.stage===stage);
          cell(row,values==null?tr('查询失败', 'Query failed'):!applicable?tr('不适用', 'Not applicable'):item?`${(item.p95_seconds*1000).toFixed(1)} ms`:tr('无足够样本', 'Insufficient samples'));
        }
        tbody.append(row);
      }
    }
    function renderConfirmationEvidence(evidence) {
      const panel=byId('confirmation-evidence');
      if(!evidence) {panel.textContent=tr('当前健康查询失败，确认依据未知。', 'Current health query failed. Confirmation evidence is unknown.');return;}
      const source=tr('来源：', 'Source: ')+(evidence.source||tr('未知', 'Unknown'))+tr('。', '. ');
      if(evidence.status==='observed'||evidence.status==='nonpositive') {
        const value=Number(evidence.increase_5m);
        const estimate=Number.isFinite(value)?value.toFixed(2):tr('未知', 'Unknown');
        panel.textContent=`${tr('节点 ', 'Node ')}${evidence.instance||tr('未知', 'Unknown')}${tr('；近 5 分钟成功等待的 Prometheus 估算增量 ', '. Estimated increase in successful waits over 5 minutes (Prometheus) · ')}${estimate}${tr('；两类计数中最旧的抓取 ', '. Oldest scrape across both counters · ')}${evidence.sampled_at?new Date(evidence.sampled_at).toLocaleString(locale):tr('未知', 'Unknown')}${tr('；稳定任期规则抓取 ', '. Stable-term rule scrape · ')}${evidence.epoch_sampled_at?new Date(evidence.epoch_sampled_at).toLocaleString(locale):tr('未知', 'Unknown')}${tr('；窗口求值 ', '. Evaluated at ')}${evidence.evaluated_at?new Date(evidence.evaluated_at).toLocaleString(locale):tr('未知', 'Unknown')}${tr('。', '. ')}${source}${tr('此值只证明内部必需确认屏障的观察结果，不等于客户端完整成功。', 'These observations cover the internal required confirmation barrier only. Client completion is unverified.')}`;
        return;
      }
      const reasons={query_failed:tr('查询失败', 'Query failed'),ambiguous:tr('候选序列互相重叠', 'Overlapping candidate series'),no_fresh_sample:tr('没有新鲜的稳定任期成功等待样本', 'No fresh samples of successful waits in a stable term')};
      panel.textContent=`${tr('确认依据未知：', 'Confirmation evidence unknown · ')}${reasons[evidence.status]||tr('来源状态不明', 'Unknown source status')}${tr('。', '. ')}${source}${tr('空闲时没有新写也可能没有正向样本。', 'Idle periods with no new writes may lack positive samples.')}`;
    }
    function svg(tag, attrs) { const el = document.createElementNS('http://www.w3.org/2000/svg', tag); for (const [k,v] of Object.entries(attrs)) el.setAttribute(k,String(v)); return el; }
    function renderChart(series, events) {
      const chart=byId('chart'), legend=byId('legend'); chart.replaceChildren(); legend.replaceChildren();
      if(series===null) { chart.append(svg('text',{x:25,y:130,fill:'#b7c5d9'}));chart.firstChild.textContent=tr('历史查询失败', 'History query failed');return; }
      const lines=[], terms=new Map(), incarnations=new Map();
      for (const item of series || []) {
        const values=(item.values || []).map(([t,v])=>[Number(t),Number(v)]).filter(([t,v])=>Number.isFinite(t)&&Number.isFinite(v));
        const instance=item.metric?.instance||'?';
        if(item.metric?.__name__==='halro_cluster_term') {
          terms.set(instance,new Map((item.values||[]).map(([t,v])=>[Number(t),String(v)]).filter(([t])=>Number.isFinite(t))));
        }
        if(item.metric?.__name__==='halro_cluster_incarnation_info') {
          const current=incarnations.get(instance)||new Map();
          for(const [t,v] of values) if(v===1) {
            const prior=current.get(t), next=item.metric.incarnation;
            current.set(t,prior&&prior!==next?tr('冲突', 'Conflict'):next);
          }
          incarnations.set(instance,current);
        }
        if(item.metric?.__name__==='halro_replication_index') {
          const exact=values.filter(([,v])=>Number.isSafeInteger(v)&&v>=0);
          if(exact.length) lines.push({instance,name:instance+' '+(item.metric?.kind||'?'),values:exact});
        }
      }
      if (!lines.length) { chart.append(svg('text',{x:25,y:130,fill:'#b7c5d9'})); chart.firstChild.textContent=tr('无历史水位样本', 'No historical index samples'); return; }
      let minT=Infinity,maxT=-Infinity,minV=Infinity,maxV=-Infinity;
      for(const line of lines) for(const [t,v] of line.values) {minT=Math.min(minT,t);maxT=Math.max(maxT,t);minV=Math.min(minV,v);maxV=Math.max(maxV,v);}
      const x=t=>55+(t-minT)/Math.max(1,maxT-minT)*815, y=v=>220-(v-minV)/Math.max(1,maxV-minV)*180;
      chart.append(svg('line',{x1:55,y1:220,x2:875,y2:220,stroke:'#6b819f'}));
      const low=svg('text',{x:5,y:220,fill:'#a9b9d1'});low.textContent=String(minV);chart.append(low);
      const high=svg('text',{x:5,y:40,fill:'#a9b9d1'});high.textContent=String(maxV);chart.append(high);
      const timeLabel=t=>new Date(t*1000).toLocaleString(locale,{month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit'});
      const start=svg('text',{x:55,y:248,fill:'#a9b9d1','font-size':12});start.textContent=timeLabel(minT);chart.append(start);
      const end=svg('text',{x:875,y:248,fill:'#a9b9d1','font-size':12,'text-anchor':'end'});end.textContent=timeLabel(maxT);chart.append(end);
      const markerKinds={role:tr('角色', 'Role'),term:tr('任期', 'Term'),incarnation:tr('集群世代', 'Incarnation'),replication_phase:tr('复制阶段', 'Replication stage'),maintenance:tr('维护', 'Maintenance'),peer_session:tr('对端会话', 'Peer session')};
      const markerGroups=new Map();
      for(const event of (events||[]).slice(0,80)) {
        const t=Date.parse(event.first_seen)/1000;
        if(!markerKinds[event.kind]||!Number.isFinite(t)||t<minT||t>maxT) continue;
        const key=event.instance+':'+t, group=markerGroups.get(key)||{t,labels:[],kinds:new Set()};
        group.labels.push(`${event.instance}${event.peer?' → '+event.peer:''} ${markerKinds[event.kind]}${tr(': ', ' · ')}${event.from} → ${event.to}${tr('（首次观测）', ' (first observed)')}`);
        group.kinds.add(event.kind);markerGroups.set(key,group);
      }
      for(const group of markerGroups.values()) {
        const color=group.kinds.has('maintenance')?'#ffcf75':group.kinds.has('peer_session')?'#ff8f9a':group.kinds.has('role')?'#5cc8ff':'#d5def1';
        const marker=svg('line',{x1:x(group.t),y1:28,x2:x(group.t),y2:220,stroke:color,'stroke-dasharray':'4 4','stroke-width':1});
        const title=svg('title',{});title.textContent=group.labels.join(tr('；', '; '));marker.append(title);chart.append(marker);
      }
      lines.forEach((line,i)=>{
        const color=colors[i%colors.length];let segment=[],previous=null;
        const draw=()=>{
          if(segment.length===1) {
            const dot=svg('circle',{cx:x(segment[0][0]),cy:y(segment[0][1]),r:3.5,fill:color});
            const title=svg('title',{});title.textContent=line.name+' · '+new Date(segment[0][0]*1000).toLocaleString(locale)+' · index '+segment[0][1];
            dot.append(title);chart.append(dot);
          } else if(segment.length>1) {
            const points=[segment[0]];
            for(let j=1;j<segment.length;j++) {points.push([segment[j][0],segment[j-1][1]],segment[j]);}
            chart.append(svg('polyline',{points:points.map(([t,v])=>x(t)+','+y(v)).join(' '),fill:'none',stroke:color,'stroke-width':2}));
          }
          segment=[];
        };
        for(const point of line.values) {
          const [t]=point, term=terms.get(line.instance)?.get(t), incarnation=incarnations.get(line.instance)?.get(t);
          if(previous&&(t-previous.t>45||term!==previous.term||incarnation!==previous.incarnation))draw();
          segment.push(point);previous={t,term,incarnation};
        }
        draw();
        const label=document.createElement('span'), dot=document.createElement('i'); dot.style.background=color; label.append(dot,document.createTextNode(line.name)); legend.append(label);
      });
      const markerLabel=document.createElement('span');markerLabel.textContent=tr('虚线：采样变化（最多 80 组，悬停查看）', 'Dashed lines mark sampled changes (up to 80 groups, hover for details)');legend.append(markerLabel);
    }
    async function readJSON(path) {
      try {
        const response=await fetch(path,{cache:'no-store'});
        return response.ok?await response.json():null;
      } catch { return null; }
    }
    let refreshGeneration=0,historyGeneration=0,lastHistoricalPollMono=-Infinity,lastHealthRenderedAt=0,lastHealthRenderedMono=NaN,healthExpiryTimer=null;
    function stopHealthExpiryTimer() {
      if(healthExpiryTimer!==null) {clearTimeout(healthExpiryTimer);healthExpiryTimer=null;}
    }
    function expireHealth() {
      if(!lastHealthRenderedAt||!Number.isFinite(lastHealthRenderedMono)||performance.now()-lastHealthRenderedMono<=30000) return;
      stopHealthExpiryTimer();
      for(const id of ['overall','client','confirmation','safety','catchup']) {
        renderSignal(id,{level:'unknown',reason:tr('当前健康查询超过 30 秒未更新', 'Health has not updated in over 30 seconds')});
      }
      byId('updated').textContent=tr('最近成功查询：', 'Last successful query: ')+new Date(lastHealthRenderedAt).toLocaleString(locale)+tr(' · 当前状态已过期', ' · current status expired');
      lastHealthRenderedAt=0;lastHealthRenderedMono=NaN;healthServerAt=NaN;healthRequestMono=NaN;
      byId('scope').textContent=tr('集群身份与采集覆盖未知 · 最近一次健康查询已过期', 'Cluster identity and coverage unknown · latest health query expired');
      byId('unexpected-members').hidden=true;
      byId('unexpected-members').textContent='';
      renderTopology(currentMembers);renderNodes(currentMembers);renderConfirmationEvidence(null);
    }
    async function refresh(forceHistory=false) {
      expireHealth();
      const generation=++refreshGeneration, historical=byId('view').value==='history';
      const pollHistory=historical&&(forceHistory||performance.now()-lastHistoricalPollMono>=60000);
      if(pollHistory) lastHistoricalPollMono=performance.now();
      const historyRequest=pollHistory?++historyGeneration:historyGeneration;
      const details=Promise.all([
        pollHistory?readJSON('/api/history?minutes='+byId('window').value):undefined,
        historical?undefined:readJSON('/api/alerts'),
        historical?undefined:readJSON('/api/latency'),
        historical?undefined:readJSON('/api/impact'),
        pollHistory?readJSON('/api/event-archive'):undefined,
        historical?undefined:readJSON('/api/client-final'),
        pollHistory?readJSON('/api/durable-transitions'):undefined,
      ]);
      const requestStarted=performance.now();
      let state=await readJSON('/api/health');
      const expiredResponse=performance.now()-requestStarted>30000;
      const invalidObservedAt=state&&!Number.isFinite(Date.parse(state.observed_at));
      if(expiredResponse||invalidObservedAt) state=null;
      if(generation===refreshGeneration) {
        const error=byId('error');
        if(state) {
          stopHealthExpiryTimer();
          lastHealthRenderedAt=Date.now();lastHealthRenderedMono=requestStarted;
          healthServerAt=Date.parse(state.observed_at);healthRequestMono=requestStarted;
          healthExpiryTimer=setTimeout(expireHealth,Math.max(1,30001-(performance.now()-requestStarted)));
          error.hidden=true;
          for(const id of ['overall','client','confirmation','safety','catchup']) renderSignal(id,state[id]);
          currentMembers=state.members||[];currentStatuses=state.member_statuses||[];
          byId('two-node').hidden=state.expected_members!==2;
          const freshCount=currentMembers.filter(fresh).length;
          const incarnations=[...new Set(currentMembers.map(m=>m.incarnation).filter(Boolean))];
          const identity=incarnations.length===1?incarnations[0]:incarnations.length>1?tr('冲突', 'Conflict'):tr('未知', 'Unknown');
          const unexpected=Array.isArray(state.unexpected_members)?state.unexpected_members:[];
          const uncertain=unexpected.filter(member=>!member.observed).length;
          byId('scope').textContent=tr('环境 ', 'Environment ')+state.environment+tr(' · 集群 ', ' · cluster ')+state.cluster+tr(' · 集群世代 ', ' · Incarnation ')+identity+tr(' · 采集 ', ' · collected ')+freshCount+'/'+state.expected_members+(unexpected.length?tr(' · 异常来源 ', ' · unexpected sources ')+unexpected.length+tr('（未证实 ', ' (unconfirmed ')+uncertain+tr('）', ')'):'');
          const unexpectedNote=byId('unexpected-members');unexpectedNote.hidden=!unexpected.length;
          unexpectedNote.textContent=unexpected.length?tr('异常来源证据：', 'Unexpected source evidence: ')+unexpected.slice(0,10).map(member=>(member.identity_missing?tr('缺少 instance 标签', 'Missing instance label'):(member.instance||tr('未知', 'Unknown')))+' '+(member.identity_missing?tr('身份不可核对', 'Unverifiable identity'):member.observed?tr('近期已观测', 'Recently observed'):tr('未证实/陈旧', 'Unconfirmed or stale'))+' · '+(member.sampled_at||tr('无有效时间', 'No valid time'))).join(tr('；', '; '))+(unexpected.length>10?tr('；另有 ', ' and ')+(unexpected.length-10)+tr(' 个', ' more'):''):'';
          byId('updated').textContent=tr('服务端观测：', 'Server observation: ')+new Date(state.observed_at).toLocaleString(locale)+tr(' · 页面更新：', ' · page updated: ')+new Date().toLocaleString(locale);
        } else {
          stopHealthExpiryTimer();
          lastHealthRenderedAt=0;lastHealthRenderedMono=NaN;healthServerAt=NaN;healthRequestMono=NaN;
          const failureReason=expiredResponse?tr('本次查询过期', 'Query expired'):invalidObservedAt?tr('观测时间无效', 'Invalid observation time'):tr('本次查询失败', 'Query failed');
          for(const id of ['overall','client','confirmation','safety','catchup']) renderSignal(id,{level:'unknown',reason:failureReason});
          currentMembers=[];currentStatuses=[];
          error.textContent=expiredResponse?tr('当前健康查询返回时已过期；请重新查询。', 'The health response was already stale on arrival. Refresh to try again.'):invalidObservedAt?tr('当前健康查询缺少有效的服务端观测时间。', 'The health response lacks a valid server observation time.'):tr('当前健康查询失败；历史证据如可用仍单独显示。', 'Current health query failed. Historical evidence remains available separately where possible.');error.hidden=false;
          byId('two-node').hidden=true;
          byId('scope').textContent=tr('集群身份与采集覆盖未知', 'Cluster identity and coverage unknown');
          byId('unexpected-members').hidden=true;byId('unexpected-members').textContent='';
          byId('updated').textContent=tr('当前状态不可用：', 'Current status unavailable: ')+new Date().toLocaleString(locale);
        }
      }
      const [historyData,currentAlerts,latency,impact,archive,clientFinal,durableArchive]=await details;
      if(historical) {
        if(pollHistory&&historyRequest===historyGeneration&&byId('view').value==='history') {
          const series=Array.isArray(historyData?.series)?historyData.series:null;
          const events=Array.isArray(historyData?.sampled_events)?historyData.sampled_events:null;
          renderChart(series,events);renderEvents(events);renderAlertHistory(series);renderEventArchive(archive);renderDurableArchive(durableArchive);
        }
        return;
      }
      if(generation!==refreshGeneration||byId('view').value!=='current') return;
      renderTopology(currentMembers);renderNodes(currentMembers);
      renderConfirmationEvidence(state?.confirmation_evidence);
      renderLiveTransitions(currentStatuses);renderAvailabilityTransitions(currentStatuses);renderReplicaStages(currentStatuses);
      renderStageLatencies(currentMembers,latency);renderAlerts(currentAlerts);
      const primary=currentMembers.find(m=>fresh(m)&&m.role==='primary'&&!m.conflicted);
      const client=tr('客户端入口：', 'Client endpoint: ')+(names[state?.client?.level]||tr('未知', 'Unknown'))+tr('；主节点内部复制阻断：', '. Primary internal replication block: ')+flag(primary?.replication_unavailable)+tr('。', '. ');
      if(impact?.observed){
        const count=name=>Number(impact.counts?.[name]??0).toFixed(1);
        byId('impact').textContent=tr('近 5 分钟服务端写路由响应（Prometheus 估算）：2xx ', 'Estimated write-route responses over 5 minutes (Prometheus) · 2xx ')+count('http_2xx')+tr('，4xx ', ', 4xx ')+count('http_4xx')+tr('，非主节点 ', ', non-primary ')+count('not_primary')+tr('，503 ', ', 503 ')+count('http_503')+tr('，超时 ', ', timeouts ')+count('timeout')+tr('，其他 5xx ', ', other 5xx ')+count('http_5xx')+tr('，取消 ', ', canceled ')+count('canceled')+tr('，写出失败 ', ', write failures ')+count('write_error')+tr('。', '. ')+client+tr('重试会重复计数；503 不一定由复制阻断造成，流式 2xx 可能随后失败，不能当作客户端完整成功。', 'Retries count separately. A 503 can have other causes. A streaming 2xx can still fail before the client receives the full response.');
      } else {
        byId('impact').textContent=tr('写路由 HTTP 结果：查询失败、成员指标缺失或尚无完整采样，未观测。', 'Write-route HTTP outcomes unobserved. The query failed, member metrics are missing or samples are incomplete.')+client+tr('不能由内部复制状态推算请求成功率。', 'Internal replication status cannot establish request success rates.');
      }
      const finalPanel=byId('client-final');
      if(clientFinal?.status==='observed'&&clientFinal.counts&&typeof clientFinal.counts==='object') {
        const classes=Object.keys(clientFinal.counts).sort();
        finalPanel.textContent=tr('近 5 分钟客户端最终结果（Prometheus 估算）：', 'Estimated final client results over 5 minutes (Prometheus) · ')+classes.map(name=>{
          const values=clientFinal.counts[name]||{};
          return name+tr('：成功 ', ' · success ')+Number(values.success||0).toFixed(1)+tr('，拒绝 ', ', rejected ')+Number(values.rejected||0).toFixed(1)+tr('，超时 ', ', timeouts ')+Number(values.timeout||0).toFixed(1)+tr('，传输失败 ', ', transport errors ')+Number(values.transport_failure||0).toFixed(1)+tr('，取消 ', ', canceled ')+Number(values.canceled||0).toFixed(1)+tr('，流不完整 ', ', incomplete streams ')+Number(values.incomplete_stream||0).toFixed(1);
        }).join(tr('；', '; '))+tr('。按部署清单声明的外部客户端结果来源估算；仅覆盖清单中的操作类别与观测者。部署声明 ID：', '. Estimates cover only operation classes and observers in the declared external client source. Deployment record ID: ')+(clientFinal.acceptance_record||tr('缺失', 'Missing'))+tr('；完整回执和流量覆盖须查目标环境验收记录。', '. Consult environment acceptance records for complete receipts and traffic coverage.');
      } else {
        const finalReasons={query_failed:tr('Prometheus 查询失败', 'Prometheus query failed'),coverage_incomplete:tr('观测者覆盖或采样连续性不完整', 'Incomplete observer coverage or sampling continuity'),empty_window:tr('窗口内无最终逻辑操作', 'No final logical operations in the window')};
        finalPanel.textContent=clientFinal?.status==='not_configured'?tr('客户端最终逻辑操作结果：未接入。', 'Final client operation outcomes · no source connected.'):tr('客户端最终逻辑操作结果：未观测（', 'Final client operation outcomes · unobserved (')+(finalReasons[clientFinal?.reason]||tr('查询或来源未满足门限', 'Query or source conditions unmet'))+tr('）。', ').');
      }
    }
    function setView(view) {
      const selected=view==='history'?'history':'current';
      byId('view').value=selected;
      for(const panel of document.querySelectorAll('[data-view]')) panel.hidden=panel.dataset.view!==selected;
    }
    byId('view').addEventListener('change',event=>{setView(event.target.value);refresh(true);});
    for(const card of document.querySelectorAll('.grid a[href^="#"]')) {
      card.addEventListener('click',()=>{
        const target=document.querySelector(card.getAttribute('href'))?.closest('[data-view]');
        if(target&&target.dataset.view!==byId('view').value){setView(target.dataset.view);refresh(true);}
      });
    }
    byId('refresh').addEventListener('click',()=>refresh(true));
    byId('window').addEventListener('change',()=>{byId('export').href='/api/evidence?minutes='+byId('window').value;refresh(true);});
    byId('node-sort').addEventListener('change',()=>renderNodes(currentMembers));
    byId('detail-close').addEventListener('click',()=>byId('node-detail').close());
    byId('alert-detail-close').addEventListener('click',()=>{alertDetailGeneration++;byId('alert-detail').close();});
    window.addEventListener('focus',expireHealth);
    document.addEventListener('visibilitychange',()=>{if(!document.hidden)expireHealth();});
    setView('current');refresh();setInterval(refresh,15000);
