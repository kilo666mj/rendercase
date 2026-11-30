(function(){
  'use strict';
  var root=document.getElementById('live');if(!root)return;
  var artifact=root.dataset.artifact,me=root.dataset.user,base='/api/v1/live/'+encodeURIComponent(artifact);
  var docEl=document.getElementById('live-doc'),titleEl=document.getElementById('live-title'),statusEl=document.getElementById('live-status'),dotEl=document.getElementById('live-dot');
  var peopleEl=document.getElementById('live-people'),errorEl=document.getElementById('live-error'),versionEl=document.getElementById('live-version');
  var checkpointBtn=document.getElementById('live-checkpoint'),finishBtn=document.getElementById('live-finish'),publishedLink=document.getElementById('live-published');
  var deletedBox=document.getElementById('live-deleted'),deletedList=document.getElementById('live-deleted-list'),deletedCount=document.getElementById('live-deleted-count');
  var LISTS={bullet:1,numbered:1,todo:1},MULTILINE={code:1,quote:1};
  var clientId='w'+randomChars(20);
  // blocks: id -> block as the server describes it, plus local edits not yet acknowledged.
  var blocks=new Map(),rows=new Map(),deleted=new Map(),order=[];
  var state={seq:0,title:titleEl.textContent,latest:0,canFinish:false};
  var focusId=null,dirty=new Map(),queue=[],inflight=false,stale=false,loaded=false;
  var presence=[],agents=new Map(),source=null,lastHeard=0,staleTimer=0,errorTimer=0,blurTimer=0,lastPresence=0;

  function randomChars(n){var a=new Uint8Array(n),s='',abc='0123456789abcdefghijklmnopqrstuvwxyz';crypto.getRandomValues(a);for(var i=0;i<n;i++)s+=abc[a[i]%36];return s}
  function el(tag,cls,text){var n=document.createElement(tag);if(cls)n.className=cls;if(text!==undefined)n.textContent=text;return n}
  async function call(method,url,body){
    var opts={method:method,headers:{}};
    if(body!==undefined){opts.headers['Content-Type']='application/json';opts.body=JSON.stringify(body)}
    var response=await fetch(url,opts),type=response.headers.get('Content-Type')||'',data=null;
    if(type.includes('application/json'))data=await response.json();
    if(!response.ok){var err=new Error((data&&data.error)||('Request failed with status '+response.status+'.'));err.status=response.status;err.code=data&&data.code;throw err}
    return data;
  }
  function showError(message){errorEl.textContent=message||'';clearTimeout(errorTimer);if(message)errorTimer=setTimeout(function(){errorEl.textContent=''},6000)}
  function setStatus(text,bad){statusEl.textContent=text;dotEl.classList.toggle('bad',!!bad)}

  // ---- inline Markdown: the same grammar as liveInlineHTML on the server, but the
  // markers stay visible (dimmed) so the caret offset never changes when a block is focused.
  var LINK=/^\[([^\]\n]+)\]\((https?:\/\/[^\s()<>"]+)\)/;
  function marker(text){return el('span','lb-m',text)}
  function decorate(text,into){
    var plain=0,i=0;
    function flush(end){if(end>plain)into.appendChild(document.createTextNode(text.slice(plain,end)))}
    while(i<text.length){
      var rest=text.slice(i),end,node;
      if(rest[0]==='`'&&(end=rest.indexOf('`',1))>1){
        flush(i);into.append(marker('`'),el('code','',rest.slice(1,end)),marker('`'));i+=end+1;plain=i;continue;
      }
      if(rest.startsWith('**')&&(end=rest.indexOf('**',2))>2){
        flush(i);node=el('strong');decorate(rest.slice(2,end),node);into.append(marker('**'),node,marker('**'));i+=end+2;plain=i;continue;
      }
      if(rest[0]==='*'&&!rest.startsWith('**')&&(end=rest.indexOf('*',1))>1&&rest[1]!==' '&&rest[end-1]!==' '){
        flush(i);node=el('em');decorate(rest.slice(1,end),node);into.append(marker('*'),node,marker('*'));i+=end+1;plain=i;continue;
      }
      if(rest[0]==='['){
        var m=LINK.exec(rest);
        // Styled, not navigable: text typed into the editor never becomes a link target here. Published versions render real links.
        if(m){flush(i);into.append(marker('['),el('span','lb-link',m[1]),marker(']('+m[2]+')'));i+=m[0].length;plain=i;continue}
      }
      i++;
    }
    flush(text.length);
  }

  // ---- caret helpers
  function caretOffset(node){
    var sel=window.getSelection();if(!sel.rangeCount||!node.contains(sel.focusNode))return null;
    var r=document.createRange();r.selectNodeContents(node);r.setEnd(sel.focusNode,sel.focusOffset);return r.toString().length;
  }
  function selectionCollapsed(){var sel=window.getSelection();return !sel.rangeCount||sel.isCollapsed}
  function setCaret(node,offset){
    var walker=document.createTreeWalker(node,NodeFilter.SHOW_TEXT),t,left=offset,last=null;
    while((t=walker.nextNode())){last=t;if(left<=t.length){place(t,left);return}left-=t.length}
    if(last)place(last,last.length);else place(node,0);
    function place(n,o){var r=document.createRange();r.setStart(n,o);r.collapse(true);var sel=window.getSelection();sel.removeAllRanges();sel.addRange(r)}
  }
  function focusBlock(id,offset){
    var row=rows.get(id);if(!row)return;
    var target=row.querySelector('.lb-text')||row;
    target.focus();
    if(target.classList.contains('lb-text'))setCaret(target,offset<0?target.textContent.length:offset);
  }

  // ---- model
  function sortOrder(){order=Array.from(blocks.keys()).sort(function(a,b){var x=blocks.get(a).pos,y=blocks.get(b).pos;return x<y?-1:x>y?1:0})}
  function attrsFor(type,from){
    var a=from||{};
    if(type==='heading')return{level:a.level||1};
    if(type==='todo')return{indent:a.indent||0,checked:!!a.checked};
    if(LISTS[type])return{indent:a.indent||0};
    return{};
  }
  function busyBy(id){
    for(var i=0;i<presence.length;i++){var p=presence[i];if(p.client_id!==clientId&&p.leased&&p.block_id===id)return p.user.display_name||'Someone'}
    return '';
  }
  function editable(){return loaded&&!stale}

  // ---- rendering
  function buildRow(b){
    var row=el('div');row.dataset.id=b.id;
    if(b.type==='divider'){row.tabIndex=0;row.appendChild(el('hr'));}
    else{
      var mark=el(b.type==='todo'?'button':'span','lb-mark');
      if(b.type==='todo'){mark.type='button';mark.setAttribute('role','checkbox')}
      var text=el('div','lb-text');text.spellcheck=b.type!=='code';
      row.append(mark,text);
    }
    row.appendChild(el('span','lb-tag'));
    rows.set(b.id,row);
    paintRow(b,true);
    return row;
  }
  function paintText(b,row){
    var text=row.querySelector('.lb-text');if(!text)return;
    var focused=document.activeElement===text,offset=focused?caretOffset(text):null;
    text.textContent='';
    if(focused||b.type==='code')text.textContent=b.text;else decorate(b.text,text);
    if(focused&&offset!==null)setCaret(text,Math.min(offset,b.text.length));
  }
  function paintRow(b,withText){
    var row=rows.get(b.id);if(!row)return;
    var isDivider=b.type==='divider';
    if(isDivider!==!row.querySelector('.lb-text')){
      // The block changed between a divider and a text block: rebuild its row in place.
      var fresh=buildRowShell(b);row.replaceWith(fresh);row=fresh;withText=true;
    }
    var attrs=b.attrs||{},who=busyBy(b.id);
    row.className='lb lb-'+b.type+(LISTS[b.type]?' lb-i'+(attrs.indent||0):'')+(b.type==='heading'?' lb-h'+(attrs.level||1):'')+(b.type==='todo'&&attrs.checked?' lb-done':'')+(who?' lb-busy':'')+(b.origin==='agent'&&!b.protected?' lb-agent':'');
    var mark=row.querySelector('.lb-mark'),text=row.querySelector('.lb-text'),tag=row.querySelector('.lb-tag');
    if(mark){
      if(b.type==='bullet')mark.textContent='•';
      else if(b.type==='todo'){mark.textContent=attrs.checked?'☑':'☐';mark.setAttribute('aria-checked',attrs.checked?'true':'false');mark.setAttribute('aria-label','Done');mark.disabled=!!who||!editable()}
      else if(b.type!=='numbered')mark.textContent='';
    }
    if(text){
      text.contentEditable=who||!editable()?'false':'plaintext-only';
      if(withText)paintText(b,row);
    }
    tag.textContent=who?who+' is editing':(b.origin==='agent'&&!b.protected?'agent':'');
  }
  function buildRowShell(b){rows.delete(b.id);var row=buildRow(b);return row}
  function placeRow(id){
    var row=rows.get(id),i=order.indexOf(id),next=null;
    for(var j=i+1;j<order.length&&!next;j++)next=rows.get(order[j])||null;
    if(next&&next.parentNode!==docEl)next=null;
    // Re-inserting a node drops its focus, so leave a row that is already in place.
    if(row.parentNode===docEl&&row.nextSibling===(next||addRow))return;
    docEl.insertBefore(row,next||addRow);
  }
  function renumber(){
    var n=[0,0,0,0];
    order.forEach(function(id){
      var b=blocks.get(id),indent=Math.min(Math.max((b.attrs&&b.attrs.indent)||0,0),3),d;
      if(b.type==='numbered'){
        n[indent]++;for(d=indent+1;d<4;d++)n[d]=0;
        var mark=rows.get(id)&&rows.get(id).querySelector('.lb-mark');if(mark)mark.textContent=n[indent]+'.';
      }else if(LISTS[b.type]){for(d=indent;d<4;d++)n[d]=0}
      else n=[0,0,0,0];
    });
  }
  function renderAll(){
    var keep=focusId,offset=keep&&rows.get(keep)?caretOffset(rows.get(keep).querySelector('.lb-text')||rows.get(keep)):null;
    rows.forEach(function(row){row.remove()});rows.clear();
    sortOrder();
    order.forEach(function(id){docEl.insertBefore(buildRow(blocks.get(id)),addRow)});
    renumber();renderDeleted();
    if(keep&&rows.get(keep)&&offset!==null)focusBlock(keep,offset);
  }
  function repaintAll(){blocks.forEach(function(b){paintRow(b,false)});titleEl.contentEditable=editable()?'plaintext-only':'false'}
  function renderDeleted(){
    deletedBox.classList.toggle('hidden',deleted.size===0);
    deletedCount.textContent=deleted.size?'('+deleted.size+')':'';
    deletedList.textContent='';
    deleted.forEach(function(b){
      var item=el('li','live-deleted-item'),restore=el('button','link-button','Restore');
      restore.type='button';restore.addEventListener('click',function(){send([{op:'restore',id:b.id}])});
      item.append(el('span','',b.type==='divider'?'— divider —':(b.text||'(empty)').slice(0,120)),restore);
      deletedList.appendChild(item);
    });
  }
  function renderPeople(){
    var seen=new Map(),now=Date.now();
    presence.forEach(function(p){if(!seen.has(p.user.id))seen.set(p.user.id,{name:p.user.display_name||'Someone',agent:false})});
    agents.forEach(function(a,id){if(now-a.at<120000)seen.set(id,{name:a.name,agent:true});else agents.delete(id)});
    peopleEl.textContent='';
    seen.forEach(function(p,id){
      var chip=el('span','live-person'+(p.agent?' agent':'')+(id===me?' me':''),p.name+(p.agent?' · agent':''));
      peopleEl.appendChild(chip);
    });
  }
  function renderMeta(){
    document.title=state.title+' · live';
    if(document.activeElement!==titleEl)titleEl.textContent=state.title;
    versionEl.textContent=state.latest?' · version '+state.latest+' published':'';
    publishedLink.classList.toggle('hidden',!state.latest);
    checkpointBtn.classList.toggle('hidden',!state.canFinish);finishBtn.classList.toggle('hidden',!state.canFinish);
  }
  function noteAgent(event){if(event.origin==='agent'&&event.actor){agents.set(event.actor.id,{name:event.actor.display_name||'Agent',at:Date.now()});renderPeople()}}

  // ---- applying server state
  function pending(id){
    if(dirty.has(id))return true;
    for(var i=0;i<queue.length;i++)if(queue[i].id===id)return true;
    return false;
  }
  function applyBlock(b){
    var cur=blocks.get(b.id);
    if(cur&&cur.rev>b.rev)return;
    if(b.deleted_at){
      if(cur){blocks.delete(b.id);var row=rows.get(b.id);if(row)row.remove();rows.delete(b.id);dirty.delete(b.id);if(focusId===b.id)focusId=null;sortOrder();renumber()}
      deleted.set(b.id,b);renderDeleted();return;
    }
    if(deleted.delete(b.id))renderDeleted();
    // While I am typing in a block, my text is newer than anything the server echoes back.
    var keepText=cur&&pending(b.id);
    var merged=Object.assign({},b,keepText?{text:cur.text,type:cur.type,attrs:cur.attrs}:{});
    var moved=!cur||cur.pos!==merged.pos,textChanged=!cur||cur.text!==merged.text||cur.type!==merged.type;
    blocks.set(b.id,merged);
    if(!rows.get(b.id)){buildRow(merged);moved=true}else paintRow(merged,textChanged);
    if(moved){sortOrder();placeRow(b.id)}
    renumber();
  }
  function applyEvent(e){
    if(e.seq>state.seq)state.seq=e.seq;
    noteAgent(e);
    if(e.op==='set_title'){state.title=e.title;renderMeta();return}
    if(e.block)applyBlock(e.block);
  }
  async function resync(){
    var doc;
    try{doc=await call('GET',base)}catch(err){
      if(err.status===401){location.reload();return}
      if(err.status===404){loaded=false;setStatus('This doc is no longer available',true);repaintAll();return}
      throw err;
    }
    if(doc.state!=='live'){location.assign('/a/'+encodeURIComponent(artifact));return}
    blocks.clear();deleted.clear();dirty.forEach(function(t){clearTimeout(t)});dirty.clear();queue.length=0;
    doc.blocks.forEach(function(b){blocks.set(b.id,b);if(b.origin==='agent'&&Date.now()-new Date(b.updated_at).getTime()<120000)agents.set(b.updated_by.id,{name:b.updated_by.display_name,at:new Date(b.updated_at).getTime()})});
    (doc.deleted||[]).forEach(function(b){deleted.set(b.id,b)});
    state.seq=doc.seq;state.title=doc.title;state.latest=doc.latest_version;state.canFinish=doc.can_finish;loaded=true;
    renderAll();renderMeta();renderPeople();repaintAll();
  }

  // ---- sending ops: one request in flight, in order
  // Every op carries an id, so resending a request whose reply was lost cannot apply it twice.
  function send(ops){ops.forEach(function(op){op.client_op_id=randomChars(12);queue.push(op)});pump()}
  async function pump(){
    if(inflight||!queue.length||!editable())return;
    inflight=true;
    var batch=queue.splice(0,50);
    try{
      var res=await call('POST',base+'/ops',{client_id:clientId,ops:batch});
      res.events.forEach(applyEvent);
    }catch(err){
      if(err.status===undefined||err.status===429||err.status>=500){
        // The server never answered (or asked us to slow down): keep the edits and retry.
        queue=batch.concat(queue);inflight=false;
        if(err.status===429)setTimeout(pump,1500);else setStale(true);
        return;
      }
      // The whole request was rolled back; show why and return to the server's state.
      showError(err.code==='block_busy'||err.code==='block_protected'||err.code==='limit_reached'?err.message:'Could not save: '+err.message);
      try{await resync()}catch(_){setStale(true)}
    }
    inflight=false;
    if(queue.length)pump();
  }
  function flushText(id){
    var timer=dirty.get(id);if(timer===undefined)return;
    clearTimeout(timer);dirty.delete(id);
    var b=blocks.get(id);if(b)send([{op:'update',id:id,text:b.text}]);
  }
  function touchText(id){
    clearTimeout(dirty.get(id));
    dirty.set(id,setTimeout(function(){flushText(id)},250));
  }
  function newBlock(after,type,text,attrs){
    var id='b_'+randomChars(20),prev=after?blocks.get(after):null;
    // "!" sorts before every key character, so this lands right after prev until the server assigns the real position.
    var b={id:id,pos:(prev?prev.pos:'')+'!',type:type,text:text,attrs:attrsFor(type,attrs),origin:'human',protected:true,rev:0};
    blocks.set(id,b);buildRow(b);sortOrder();placeRow(id);renumber();
    send([{op:'insert',id:id,after:after||null,type:type,text:text,attrs:b.attrs}]);
    return id;
  }
  function retype(b,type,text,attrs){
    flushText(b.id);
    b.type=type;b.attrs=attrsFor(type,attrs);if(text!==undefined)b.text=text;
    paintRow(b,true);renumber();
    var op={op:'update',id:b.id,type:type,attrs:b.attrs};if(text!==undefined)op.text=text;
    send([op]);
  }
  function removeBlock(id){
    var b=blocks.get(id);if(!b)return;
    clearTimeout(dirty.get(id));dirty.delete(id);
    blocks.delete(id);var row=rows.get(id);if(row)row.remove();rows.delete(id);
    deleted.set(id,Object.assign({},b,{deleted_at:new Date().toISOString()}));
    sortOrder();renumber();renderDeleted();
    send([{op:'delete',id:id}]);
  }

  // ---- editing
  function blockOf(node){var row=node&&node.closest?node.closest('.lb'):null;return row?blocks.get(row.dataset.id):null}
  function readText(node,b){var t=node.textContent.replace(/\r/g,'');return MULTILINE[b.type]?t:t.replace(/\n/g,' ')}
  var SHORTCUTS=[[/^### /,'heading',{level:3}],[/^## /,'heading',{level:2}],[/^# /,'heading',{level:1}],[/^[-*] /,'bullet'],[/^1[.)] /,'numbered'],[/^> /,'quote'],[/^```/,'code']];
  docEl.addEventListener('input',function(e){
    var b=blockOf(e.target);if(!b||!e.target.classList.contains('lb-text'))return;
    b.text=readText(e.target,b);
    var box=(b.type==='paragraph'||b.type==='bullet')&&/^\[([ xX]?)\] /.exec(b.text);
    if(box){
      // "[] ", "[ ] " or "[x] " makes a checkbox, also after "- " has already made a bullet.
      clearTimeout(dirty.get(b.id));dirty.delete(b.id);
      retype(b,'todo',b.text.slice(box[0].length),{indent:(b.attrs||{}).indent||0,checked:/x/i.test(box[1])});focusBlock(b.id,0);return;
    }
    if(b.type==='paragraph'){
      if(b.text==='---'){retype(b,'divider','');focusBlock(newBlock(b.id,'paragraph',''),0);return}
      for(var i=0;i<SHORTCUTS.length;i++){
        var s=SHORTCUTS[i],m=s[0].exec(b.text);
        if(m){clearTimeout(dirty.get(b.id));dirty.delete(b.id);retype(b,s[1],b.text.slice(m[0].length),s[2]);focusBlock(b.id,0);return}
      }
    }
    touchText(b.id);
  });
  docEl.addEventListener('keydown',function(e){
    var b=blockOf(e.target);if(!b||!editable())return;
    var row=rows.get(b.id),i=order.indexOf(b.id),prevId=i>0?order[i-1]:null,nextId=i<order.length-1?order[i+1]:null;
    if(b.type==='divider'){
      if(e.key==='Backspace'||e.key==='Delete'){e.preventDefault();removeBlock(b.id);if(prevId)focusBlock(prevId,-1);else if(nextId)focusBlock(nextId,0)}
      else if(e.key==='Enter'){e.preventDefault();focusBlock(newBlock(b.id,'paragraph',''),0)}
      else if(e.key==='ArrowUp'&&prevId){e.preventDefault();focusBlock(prevId,-1)}
      else if(e.key==='ArrowDown'&&nextId){e.preventDefault();focusBlock(nextId,0)}
      return;
    }
    var node=row.querySelector('.lb-text');if(e.target!==node)return;
    var offset=caretOffset(node);if(offset===null)return;
    var text=readText(node,b),attrs=b.attrs||{};
    if(e.key==='Enter'&&!e.isComposing){
      if(MULTILINE[b.type]){
        // Enter on an empty last line leaves the block.
        if(e.shiftKey||offset<text.length||!/\n$/.test(text))return;
        e.preventDefault();
        b.text=text.replace(/\n+$/,'');paintText(b,row);touchText(b.id);flushText(b.id);
        focusBlock(newBlock(b.id,'paragraph',''),0);return;
      }
      e.preventDefault();
      if(LISTS[b.type]&&text===''){retype(b,'paragraph','');focusBlock(b.id,0);return}
      b.text=text.slice(0,offset);paintText(b,row);touchText(b.id);flushText(b.id);
      var type=LISTS[b.type]?b.type:'paragraph';
      focusBlock(newBlock(b.id,type,text.slice(offset),{indent:attrs.indent||0}),0);
      return;
    }
    if(e.key==='Backspace'&&offset===0&&selectionCollapsed()){
      if(b.type!=='paragraph'){e.preventDefault();retype(b,'paragraph');focusBlock(b.id,0);return}
      if(!prevId)return;
      var prev=blocks.get(prevId);
      e.preventDefault();
      if(prev.type==='divider'){if(!busyBy(prevId))removeBlock(prevId);return}
      if(busyBy(prevId)||MULTILINE[prev.type]){if(text===''){removeBlock(b.id);focusBlock(prevId,-1)}return}
      flushText(prevId);
      var join=prev.text.length;
      prev.text+=text;paintRow(prev,true);
      removeBlock(b.id);
      send([{op:'update',id:prevId,text:prev.text}]);
      focusBlock(prevId,join);
      return;
    }
    if(e.key==='Tab'){
      if(LISTS[b.type]){
        e.preventDefault();
        var indent=Math.min(3,Math.max(0,(attrs.indent||0)+(e.shiftKey?-1:1)));
        if(indent!==(attrs.indent||0)){flushText(b.id);b.attrs=attrsFor(b.type,{indent:indent,checked:attrs.checked});paintRow(b,false);renumber();send([{op:'update',id:b.id,attrs:b.attrs}])}
      }else if(b.type==='code'&&!e.shiftKey){e.preventDefault();document.execCommand('insertText',false,'\t')}
      return;
    }
    if(e.key==='ArrowUp'&&offset===0&&prevId){e.preventDefault();focusBlock(prevId,-1)}
    else if(e.key==='ArrowDown'&&offset>=text.length&&nextId){e.preventDefault();focusBlock(nextId,0)}
  });
  docEl.addEventListener('paste',function(e){
    var b=blockOf(e.target);if(!b||!e.target.classList.contains('lb-text')||MULTILINE[b.type])return;
    var pasted=(e.clipboardData||window.clipboardData).getData('text/plain');if(!/\n/.test(pasted))return;
    e.preventDefault();
    var lines=pasted.split(/\r?\n/).map(function(l){return l.replace(/\s+$/,'')}).filter(function(l){return l.trim()!==''}).slice(0,40);
    if(!lines.length)return;
    document.execCommand('insertText',false,lines[0]);
    b.text=readText(e.target,b);touchText(b.id);flushText(b.id);
    var after=b.id,type=LISTS[b.type]?b.type:'paragraph';
    lines.slice(1).forEach(function(line){after=newBlock(after,type,line,{indent:(b.attrs||{}).indent||0})});
    focusBlock(after,-1);
  });
  docEl.addEventListener('click',function(e){
    var b=blockOf(e.target);if(!b)return;
    if(e.target.classList.contains('lb-mark')&&b.type==='todo'&&editable()&&!busyBy(b.id)){
      flushText(b.id);b.attrs=attrsFor('todo',{indent:(b.attrs||{}).indent,checked:!(b.attrs||{}).checked});paintRow(b,false);send([{op:'update',id:b.id,attrs:b.attrs}]);
    }
  });
  docEl.addEventListener('focusin',function(e){
    var b=blockOf(e.target);if(!b)return;
    clearTimeout(blurTimer);
    if(focusId&&focusId!==b.id)flushText(focusId);
    focusId=b.id;
    var row=rows.get(b.id),text=row&&row.querySelector('.lb-text');
    if(text&&e.target===text&&text.firstElementChild){
      // Swap the decorated view for plain text. The characters are identical, so the caret keeps its offset.
      requestAnimationFrame(function(){if(document.activeElement===text){var offset=caretOffset(text);text.textContent=b.text;if(offset!==null)setCaret(text,offset)}});
    }
    sendPresence();
  });
  docEl.addEventListener('focusout',function(e){
    var b=blockOf(e.target);if(!b)return;
    // Browsers keep a trailing line break so the last empty line shows; it is not content.
    if(MULTILINE[b.type]&&/\n$/.test(b.text)&&e.target.classList.contains('lb-text')){b.text=b.text.replace(/\n$/,'');touchText(b.id)}
    flushText(b.id);
    var row=rows.get(b.id);
    if(row){var text=row.querySelector('.lb-text');if(text&&b.type!=='code'){text.textContent='';decorate(b.text,text)}}
    blurTimer=setTimeout(function(){if(focusId===b.id){focusId=null;sendPresence()}},200);
  });
  // An invisible end marker that rows are inserted before. It shows a prompt while the doc is empty.
  var addRow=el('div','live-end');docEl.appendChild(addRow);
  // Clicking blank space works like a page: beside a line puts the caret at its end, below the last line starts typing at the end.
  docEl.addEventListener('mousedown',function(e){
    if(e.button!==0||!editable()||(e.target!==docEl&&e.target!==addRow))return;
    e.preventDefault();
    for(var i=0;i<order.length;i++){
      var row=rows.get(order[i]);
      if(row&&row.getBoundingClientRect().bottom>=e.clientY){if(!busyBy(order[i])){focusBlock(order[i],-1);return}break}
    }
    var last=order.length?order[order.length-1]:null,b=last&&blocks.get(last);
    if(b&&b.type==='paragraph'&&b.text===''&&!busyBy(last))focusBlock(last,0);
    else focusBlock(newBlock(last,'paragraph',''),0);
  });

  titleEl.addEventListener('keydown',function(e){if(e.key==='Enter'){e.preventDefault();titleEl.blur()}});
  titleEl.addEventListener('blur',function(){
    var title=titleEl.textContent.replace(/\s+/g,' ').trim();
    if(!title||title===state.title||!editable()){titleEl.textContent=state.title;return}
    state.title=title;renderMeta();send([{op:'set_title',title:title}]);
  });

  // ---- publish
  async function snapshot(finish){
    checkpointBtn.disabled=finishBtn.disabled=true;
    try{
      dirty.forEach(function(_,id){flushText(id)});
      for(var waited=0;(inflight||queue.length)&&waited<50;waited++)await new Promise(function(r){setTimeout(r,100)});
      var out=await call('POST',base+'/snapshot',{finish:finish});
      state.latest=out.version;renderMeta();
      if(finish)location.assign('/a/'+encodeURIComponent(artifact));else showError('Saved as version '+out.version+'.');
    }catch(err){showError(err.message)}
    checkpointBtn.disabled=finishBtn.disabled=false;
  }
  checkpointBtn.addEventListener('click',function(){snapshot(false)});
  finishBtn.addEventListener('click',function(){if(window.confirm('Finish these notes? They are published as a version and closed for editing. You can reopen them later.'))snapshot(true)});

  // ---- presence and leases
  function sendPresence(leave){
    if(!loaded)return;
    var body={client_id:clientId,block_id:focusId||'',focus:!!focusId&&!document.hidden,leave:!!leave};
    lastPresence=Date.now();
    if(leave){navigator.sendBeacon(base+'/presence',new Blob([JSON.stringify(body)],{type:'application/json'}));return}
    // The reply says whether this tab holds the lease, but a refusal needs no handling here:
    // the holder's presence arrives on the stream and paints the block as busy and read-only.
    call('POST',base+'/presence',body).catch(function(){});
  }
  // A lease lasts 8 seconds, so a focused block renews every 4; idle tabs report every 15.
  setInterval(function(){if(stale)return;if((focusId&&!document.hidden)||Date.now()-lastPresence>=15000)sendPresence()},4000);
  setInterval(renderPeople,15000);
  window.addEventListener('pagehide',function(){dirty.forEach(function(_,id){flushText(id)});sendPresence(true)});
  document.addEventListener('visibilitychange',function(){if(!document.hidden)sendPresence()});

  // ---- event stream
  function setStale(on){
    if(stale===on)return;
    stale=on;root.classList.toggle('live-stale',on);
    setStatus(on?'Reconnecting — this view may be out of date':'Live',on);
    repaintAll();
    if(!on)pump();
  }
  function openStream(){
    if(source)source.close();
    source=new EventSource(base+'/events?since='+state.seq);
    lastHeard=Date.now();
    source.addEventListener('open',function(){lastHeard=Date.now();clearTimeout(staleTimer);staleTimer=0;setStale(false);setStatus('Live',false);sendPresence()});
    source.addEventListener('ping',function(){lastHeard=Date.now()});
    source.addEventListener('op',function(e){lastHeard=Date.now();applyEvent(JSON.parse(e.data))});
    source.addEventListener('reset',function(){resync().catch(function(){setStale(true)})});
    source.addEventListener('presence',function(e){presence=JSON.parse(e.data).clients||[];renderPeople();blocks.forEach(function(b){paintRow(b,false)})});
    source.addEventListener('state',function(e){
      var s=JSON.parse(e.data);
      if(s.state!=='live'){location.assign('/a/'+encodeURIComponent(artifact));return}
      state.latest=s.latest_version;state.title=s.title;renderMeta();
    });
    source.addEventListener('error',function(){
      if(!staleTimer)staleTimer=setTimeout(function(){setStale(true)},4000);
      if(source.readyState===EventSource.CLOSED){
        // The server refused the stream (signed out, access removed, too many tabs): check, then retry.
        setTimeout(function(){resync().then(function(){if(loaded)openStream()}).catch(function(){openStream()})},5000);
      }
    });
  }

  // A connection can die without an error event, so the server pings and silence means stale.
  setInterval(function(){if(source&&loaded&&navigator.onLine&&Date.now()-lastHeard>45000){setStale(true);openStream()}},5000);
  window.addEventListener('offline',function(){if(loaded)setStale(true)});
  window.addEventListener('online',function(){if(loaded)openStream()});

  setStatus('Loading…',false);
  resync().then(function(){if(loaded)openStream()}).catch(function(err){setStatus('Could not load this doc',true);showError(err.message)});
})();
