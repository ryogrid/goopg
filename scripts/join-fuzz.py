#!/usr/bin/env python3
"""Random queries and DML statements, compared between goopg and PostgreSQL 18.3.

    scripts/join-fuzz.py [--setup] GOOPG_PORT PG_PORT

--setup creates the tables t0 to t6 and the views v1 to v11 in both servers. It drops
tables of these names, with their views. Both servers listen on 127.0.0.1 and accept
user postgres; psql comes from PATH or $PSQL. Environment:

    SEED=1    start of the random numbers
    T=50      seconds to run; N=1000 runs a fixed number of queries instead
    K=4       shrink the first K queries of each class
    BIG=1     also use t5 (3000 rows), and keys that mix two query levels
    NO=a,b    leave out: outeragg sublink outeron subq group union full lateral
              distinct row view alias dml srf generated
    DML=1     DML statements only; a statement runs in a transaction that reads its
              table afterwards and is rolled back
    SET=a;b   settings for goopg, e.g. "set enable_hashjoin=off"
    LOG=file  write every query that differs

To compare two builds use the same SEED and N with K=0, and diff the LOG files.
An assertion build of PostgreSQL can abort on such queries; the query is then
discarded, and the run goes on after recovery. Design: docs/design/postgres-fdw/12, section 10.
"""
import os, random, re, subprocess, sys, time

PSQL = os.environ.get('PSQL', 'psql')
SETTINGS = [x for x in os.environ.get('SET', '').split(';') if x.strip()]


class Server:
    """One persistent psql; a query ends with an echoed counter."""

    def __init__(self, port, settings=()):
        self.port, self.settings, self.lost, self.p = port, settings, 0, None
        self.open()

    def open(self):
        """Connect, waiting for a server that is still in crash recovery."""
        for _ in range(120):
            if self.p:
                self.p.kill()
                self.p.wait()
            self.p = subprocess.Popen(
                ['stdbuf', '-oL', PSQL, '-X', '-q', '-At', '-h', '127.0.0.1', '-p', str(self.port), '-U', 'postgres',
                 '-d', 'postgres', '-P', 'null=~', '-v', 'VERBOSITY=verbose'],
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
            self.n = 0
            if self.send('select 1') == ['1']:
                for s in self.settings:
                    self.send(s)
                return
            time.sleep(.5)
        sys.exit(f'port {self.port}: no connection')

    def send(self, q):
        """The lines of output, or None when the connection ended."""
        self.n += 1
        mark = f'@@{self.n}'
        out = []
        try:
            self.p.stdin.write(q + ';\n\\echo ' + mark + '\n')
            self.p.stdin.flush()
        except BrokenPipeError:
            return None
        while True:
            line = self.p.stdout.readline()
            if line == '':
                return None
            line = line.rstrip('\n')
            if line == mark:
                return out
            out.append(line)

    def run(self, q):
        out = self.send(q)
        if out is None:
            self.lost += 1
            self.open()
            return ('ERR', LOST)
        for line in out:
            k = re.match(r'(ERROR|FATAL|PANIC):\s+(\w{5}): (.*)', line)
            if k:
                return ('ERR', k[2] + ' ' + k[3])
        return ('OK', sorted(out))


LOST = 'lost connection'


class N:
    """Texts and nodes in order, and simpler replacements for the shrinker."""
    __slots__=('parts','alts')
    def __init__(s,parts,alts=()): s.parts=parts; s.alts=list(alts)
    def __str__(s): return ''.join(map(str,s.parts))
R=random.Random()
TABS={'t1':'abc','t2':'abd','t3':'ae','t4':'abf','t0':'ab','t6':'abgh'}
VIEWS={'v1':('abc','select * from t1'),
 'v2':('pqk',"select a as p, coalesce(b, 7) as q, 1 as k from t2"),
 'v3':('ab','select b, a from t1 where c is not null'),
 'v4':('xyz','select r1.a, r2.d, r1.b from t1 r1 left join t2 r2 on r1.a = r2.a'),
 'v5':('gn','select b, count(*) from t4 group by b'),
 'v6':('pq','select p + 1, q from v2 where q <> 1'),
 'v7':('wk','select length(x::text), x.a from t4 x'),
 'v8':('ab','select a, b from t0 union all select a, e from t3'),
 'v9':('abf','select v.a, x.b, 3 from v3 v join t4 x on v.a = x.a'),
 'v10':('ab','select a, b from v1 where b < 3 with check option'),
 'v11':('ahbg','select a, h, b, g from t6 where a is not null and exists (select 1 from t3 where t3.a = t6.a)')}
# What DML can write: the table, the columns that take a value, the table behind it.
TARGETS={'t1':('abc','bc','t1'),'t2':('abd','abd','t2'),'t4':('abf','abf','t4'),'t6':('abgh','ab','t6'),'v1':('abc','bc','t1'),
 'v2':('pqk','p','t2'),'v3':('ab','b','t1'),'v6':('pq','','t2'),'v10':('ab','b','t1'),'v11':('ahbg','ab','t6')}
ctr=0; big=0
BIG = os.environ.get('BIG') == '1'
OPTS = set(os.environ.get('NO', '').split(','))
def on(x): return x not in OPTS
if not on('generated'):
    del TABS['t6'], VIEWS['v11'], TARGETS['t6'], TARGETS['v11']
def newa():
    global ctr; ctr+=1; return f'r{ctr}'
def pick(l): return R.choice(l)
def col(sc):
    a,cs=pick(sc); return f'{a}.{pick(cs)}'
def row(sc): return pick(sc)[0]
def scal(sc,outer,d,simple=False):
    if on('row') and R.random()<.05: return N(['length(',row(outer if outer and R.random()<.2 else sc),'::text)'],[col(sc),'1'])
    x=R.random()
    if x<.72 or simple:
        if outer and R.random()<.25: return N([col(outer)],['1'])
        return N([col(sc)],['1'])
    if x<.80: return N([str(pick([0,1,2,3]))])
    if x<.9:
        a,b=scal(sc,outer,d+1,True),scal(sc,outer,d+1,True); return N(['coalesce(',a,', ',b,')'],[a,b])
    if x<.95 or d>2 or not on('sublink'): 
        a=scal(sc,outer,d+1,True); return N(['(',a,' + 1)'],[a])
    return scalsub(sc,outer,d+1)
def scalsub(sc,outer,d):
    f,isc=frm(sc+outer,d+1,R.choice([1,1,2]))
    k=R.random()
    w=where(isc,sc+outer,d+1)
    if k<.6: agg=pick(['count','max','min','sum','count(distinct ']) ; tgt=N([agg+('' if '(' in agg else '('),scal(isc,[],d+2,True),')'],['count(*)','max(1)'])
    elif k<.72 and on('outeragg'):
        tgt=N(['max(',scal(isc,sc+outer,d+2,True),')'],['count(*)'])
    else:
        o=scal(isc,[],d+2,True)
        if BIG and R.random()<.5:  # a key equality alone, no LIMIT; the target may read the outer row
            t=pick(list(TABS)); x=newa()
            return N(['(select ',scal([(x,TABS[t])],sc+outer,d+2,True),f' from {t} {x} where {x}.{pick(TABS[t])} = {col(sc)})'],['1'])
        return N(['(select ',o,' from ',f,w,' order by 1 limit 1)'],['1',col(sc)])
    return N(['(select ',tgt,' from ',f,w,')'],['1'])
def cond(sc,outer,d):
    if on('row') and R.random()<.07:
        a,b=row(sc),row(sc+outer)
        if R.random()<.5:  # rows of different types are an error
            t=pick(list(TABS)); x=newa()
            return pick([N([a,pick([' = ',' <> ',' < ',' >= ',' is distinct from ']),b],['true','false']),
                N([a,pick([' in ',' not in ']),f'(select {x} from {t} {x})'],['true','false']),
                N([a,'.* = ',b,'.*'],['true','false'])])
        return pick([N([a,' is ',pick(['','not ']),'null'],['true','false']),N([a,'::text ',pick(['=','is distinct from']),' ',b,'::text'],['true','false'])])
    x=R.random()
    if x<.38:
        a,b=scal(sc,outer,d),scal(sc,outer,d); return N([a,pick([' = ',' = ',' = ',' < ',' <> ',' <= ']),b],['true','false'])
    if x<.46: return N([scal(sc,outer,d),' is ',pick(['','','not ']),'null'],['true','false'])
    if x<.50: return N([scal(sc,outer,d),' is distinct from ',scal(sc,outer,d)],['true','false'])
    if x<.62: a,b=cond(sc,outer,d+1),cond(sc,outer,d+1); return N(['(',a,' or ',b,')'],[a,b,'true'])
    if x<.70: a,b=cond(sc,outer,d+1),cond(sc,outer,d+1); return N(['(',a,' and ',b,')'],[a,b,'true'])
    if x<.75: a=cond(sc,outer,d+1); return N(['(not ',a,')'],[a,'true'])
    if d>2 or not on('sublink'): return N([scal(sc,outer,9),' = ',scal(sc,outer,9)],['true'])
    f,isc=frm(sc+outer,d+1,R.choice([1,1,2,3]))
    w=where(isc,sc+outer,d+1)
    if x<.87:
        return N([pick(['','','not ']),'exists (select 1 from ',f,w,')'],['true','false'])
    return N([scal(sc,outer,d+1),pick([' in (',' in (',' not in (',' = any (',' <> all (',' < any (']),'select ',scal(isc,sc+outer if R.random()<.15 else [],d+2),' from ',f,w,')'],['true','false'])
def where(sc,outer,d):
    k=R.choice([0,1,1,2] if d else [0,1,1,2,3])
    if not k: return N([''])
    parts=[' where ']
    cs=[]
    for i in range(k):
        # correlated equality
        if outer and R.random()<.5: c=N([col(sc),pick([' = ',' = ',' = ',' < ']),col(outer)],['true'])
        else: c=cond(sc,outer,d)
        if i: parts.append(' and ')
        parts.append(c)
    return N(parts,[''])
def frm(outer,d,n,lat=None):
    global big
    if n==1:
        a=newa()
        if R.random()<.2 and d<3 and on('subq'):
            return subq(outer if (lat is not None and R.random()<.4) else [],d+1,a)
        if R.random()<.08 and on('srf') and not (BIG and big):
            arg=col(outer) if lat is not None and outer else pick(['2','3','0'])
            if R.random()<.5: return N([f'generate_series(1, {arg}) ',a,'(a)']),[(a,'a')]
            return N([f'unnest(array[{arg}, 2, null], array[1, 2]) ',a,'(a,b)']),[(a,'ab')]
        if BIG and big<1 and R.random()<.4: big+=1; return N(['t5 ',a]),[(a,'abc')]
        if on('view') and R.random()<.2:
            t=pick(list(VIEWS)); cs=VIEWS[t][0]
        else: t=pick(list(TABS)); cs=TABS[t]
        if on('alias') and R.random()<.12:  # new names, also those of other columns of the table
            new=R.sample('abcdxyz',R.randrange(1,len(cs)+1)); rest=cs[len(new):]
            if not set(new)&set(rest): return N([t,' ',a,'(',','.join(new),')']),[(a,''.join(new)+rest)]
        return N([t,' ',a]),[(a,cs)]
    k=R.randrange(1,n)
    l,ls=frm(outer,d,k); 
    r,rs=frm(outer,d,n-k)
    jt=pick(['join','left join','left join','left join','right join','full join'] )
    if jt=='full join' and not on('full'): jt='left join'
    if n-k>1: r=N(['(',r,')'],[r])
    sc=ls+rs
    if jt=='full join': on_=N([col(ls),' = ',col(rs)]); 
    else:
        if BIG and outer and R.random()<.5: parts=[N([col(rs),' = ',col(ls),' + ',col(outer)],['true'])]
        else: parts=[N([col(ls),pick([' = ',' = ',' = ',' < ',' <> ']),col(rs)],['true'])]
        while R.random()<.35: parts+=[' and ',cond(sc,outer if R.random()<.3 and on('outeron') else [],d+1)]
        on_=N(parts)
    alts=[]
    return N([l,' ',jt,' ',r,' on ',on_],[l,r,N([l,' join ',r,' on ',on_]),N([l,' left join ',r,' on ',on_])]),sc
def subq(outer,d,a):
    f,sc=frm(outer,d,R.choice([1,1,2]))
    w=where(sc,outer,d)
    k=R.random()
    if k<.3 and on('group'):
        g=scal(sc,[],9,True)
        return N(['(select ',g,' as g, count(',scal(sc,[],9,True),') as n, max(',scal(sc,[],9,True),') as m from ',f,w,' group by 1',N([' having ',pick(['count(*) > 1','max('+str(scal(sc,[],9,True))+') is not null']) ],['']) if R.random()<.3 else '',') ',a]),[(a,'gnm')]
    c1,c2,c3=scal(sc,outer,d+1),scal(sc,outer,d+1),pick(['1','coalesce('+col(sc)+', 5)',col(sc)])
    if k<.42: return N([N(['(select distinct '],['(select ']),c1,' as p, ',c2,' as q, ',c3,' as k from ',f,w,') ',a]),[(a,'pqk')]
    if k<.52 and on('union'):
        f2,sc2=frm(outer,d,1)
        return N(['(select ',c1,' as p, ',c2,' as q, ',c3,' as k from ',f,w,pick([' union all ',' union ',' except ',' intersect ']),'select ',scal(sc2,[],9,True),', ',scal(sc2,[],9,True),', 1 from ',f2,') ',a]),[(a,'pqk')]
    return N(['(select ',c1,' as p, ',c2,' as q, ',c3,' as k from ',f,w,') ',a]),[(a,'pqk')]
def query():
    global ctr,big; ctr=0; big=0
    n=R.choice([1,2,2,3,3,4])
    f,sc=frm([],0,n)
    if R.random()<.25 and on('lateral'):
        a=newa(); 
        s,ss=subq(sc,1,a); f=N([f,N([pick([', lateral ',' cross join lateral ']),s],[''])]); sc=sc+ss
    w=where(sc,[],0)
    if R.random()<.25 and on('group'):
        g=[scal(sc,[],1) for _ in range(R.choice([0,1,2]))]
        aggs=[N([pick(['count','sum','max','min']),'(',scal(sc,[],2,True),')'],['count(*)']) for _ in range(R.choice([1,2]))]
        t=[]
        for x in g+aggs: t+=[', ' if t else '',x]
        if g: extra=N([' group by ',','.join(str(i+1) for i in range(len(g)))])
        else: extra=''
        h=N([' having ',pick(['count(*)','max('+col(sc)+')']),pick([' > 1',' is not null',' = 2'])],['']) if R.random()<.3 else ''
        return N(['select ',*t,' from ',f,w,extra,h])
    t=[]
    k=R.choice([1,2,3,4])
    for i in range(k):
        x=N([row(sc)],['1']) if on('row') and R.random()<.1 else scal(sc,[],1); t.append(N([', ' if i else '',x],[] if i==0 else ['']))
    if R.random()<.12 and on('distinct'): return N(['select ',N(['distinct '],['']),*t,' from ',f,w])
    if R.random()<.06 and on('srf'):
        srf=N([pick(['generate_series(1, ','generate_series(']),scal(sc,[],2,True),pick([')',', 2)',' + 1)'])],['generate_series(1, 2)'])
        if R.random()<.5: return N(['select ',*t,', ',srf,' from ',f,w])
        return N(['select ',*t,' from ',f,w,' order by ',srf])
    return N(['select ',*t,' from ',f,w])


def returning(sc,d=1,own=''):
    """own is the target where the other columns depend on which match is used."""
    if R.random()<.3: return N([''])
    if R.random()<.2: return N([' returning '+(own+'.*' if own else '*')],[''])
    t=[]
    for i in range(R.choice([1,2,3])):
        x=N([row(sc)],['1']) if R.random()<.15 and on('row') else scal(sc,[],d)
        t.append(N([', ' if i else '',x],[] if i==0 else ['']))
    return N([' returning ',*t],[''])


def assignments(cols,sc,outer):
    """SET, each column at most once."""
    names=R.sample(cols,R.randrange(1,len(cols)+1))
    if len(names)>1 and R.random()<.25:
        f,isc=frm(sc,2,1)
        return N(['(',', '.join(names),') = (select ',', '.join(str(scal(isc,sc,9)) for _ in names),' from ',f,where(isc,sc,2),' order by ',
                  ', '.join(str(i+1) for i in range(len(names))),' limit 1)'])
    return N([x for i,c in enumerate(names) for x in (', ' if i else '',c,' = ',scal(sc,outer,1))])


def dml():
    """A statement whose effect does not depend on the order of the joined rows."""
    global ctr,big; ctr=0; big=0
    name=pick(list(TARGETS)); cols,setc,base=TARGETS[name]
    if not on('view'): name=base; cols,setc,base=TARGETS[name]
    a=newa(); t=[(a,cols)]
    kind=pick(['update','update','delete','insert','merge','merge'])
    if kind!='delete' and not setc: kind='delete'
    if kind=='insert':
        f,sc=frm([],0,R.choice([1,1,2]))
        q=N(['insert into ',name,' as ',a,' (',', '.join(setc),') select ',', '.join(str(scal(sc,[],1)) for _ in setc),' from ',f,where(sc,[],0),returning(t)])
    elif kind=='merge':
        f,sc=frm([],0,R.choice([1,1,1,2]))
        on_=N([col(t),' = ',col(sc)])
        if R.random()<.3: on_=N([on_,' and ',cond(t+sc,[],1)],[on_])
        q=['merge into ',name,' ',a,' using ',f,' on ',on_]
        for w in R.sample(['m','m','n','s'],R.choice([1,2,3])):
            both={'m':t+sc,'n':sc,'s':t}[w]
            q.append({'m':' when matched','n':' when not matched','s':' when not matched by source'}[w])
            if R.random()<.5: q.append(N([' and ',cond(both,[],1)],['']))
            if w=='n':
                q.append(pick([' then do nothing',N([' then insert (',', '.join(setc),') values (',', '.join(str(scal(sc,[],1)) for _ in setc),')'])]))
            else: q.append(pick([' then do nothing',' then delete',N([' then update set ',assignments(setc,both,[])]),N([' then update set ',assignments(setc,both,[])])]))
        # PostgreSQL gives a constant of the source where NOT MATCHED BY SOURCE has none.
        by=' by source' in str(N(q))
        r=returning(t+sc if not by and R.random()<.7 else t,own=a if by else '')
        q=N(q+[N([str(r).replace(' returning ',' returning merge_action(), ',1)],[r,'']) if R.random()<.3 else r])
    else:
        f=''; w=where(t,[],0)
        if R.random()<.5:  # another item of FROM: only its existence counts
            f,sc=frm([],0,R.choice([1,1,2])); w=where(t+sc,[],0)
            f=N([' from ' if kind=='update' else ' using ',f])
        if kind=='update': q=N(['update ',name,' ',a,' set ',assignments(setc,t,[]),f,w,returning(t,own=a if f else '')])
        else: q=N(['delete from ',name,' ',a,f,w,returning(t,own=a if f else '')])
    return N(['begin; ',q,f"; select '=', * from {base}; rollback"])


def verdict(g, p, q, b=None):
    """None when both agree or PostgreSQL's answer is no oracle, else the class."""
    b = b or p.run(q)
    if b[0] == 'ERR' and b[1][:5] not in ('21000', '44000'):
        return None
    a = g.run(q)
    if a == b or (a[0] == b[0] == 'ERR' and a[1][:5] == b[1][:5]):
        return None
    if a[0] == 'ERR':
        if a[1].startswith('42804 cannot compare record types'):
            return None  # it depends on the rows that the plan compares
        if a[1] == LOST:
            return LOST
        return 'E:' + a[1][:5] + re.sub(r'\d+|"[^"]*"|\b[a-z]\w*/\S*', '#', a[1][5:])
    if b[0] == 'ERR':
        return 'M:' + b[1]
    return 'W'


def kind(v):
    """The four counts of the summary, and two that are neither."""
    if v == 'W':
        return 'other rows'
    if v == LOST:
        return 'lost connections'
    if v[0] == 'M':
        return 'missing errors'
    return {'XX000': 'XX000', '57014': 'timeouts'}.get(v[2:7], 'other errors')


def nodes(n,out):
    if isinstance(n,N):
        out.append(n)
        for c in n.parts: nodes(c,out)
    return out
def shrink(g,p,q,v,limit=400):
    tries=0
    again=True
    while again and tries<limit:
        again=False
        for n in nodes(q,[]):
            for alt in list(n.alts):
                op,oa=n.parts,n.alts
                if len(str(alt))>=len(str(n)) and str(alt)not in('true',) : continue
                n.parts=[alt]; n.alts=[]
                tries+=1
                if str(alt)!=''.join(map(str,op)) and verdict(g,p,str(q))==v: again=True; break
                n.parts,n.alts=op,oa
            if tries>=limit: break
    return q


SETUP='''create table t5(a int primary key, b int, c int); create index on t5(b);
insert into t5 select i, nullif(i%50,7), nullif(i%7,3) from generate_series(1,3000) i; analyze t5;
create table t0(a int, b int); create table t1(a int primary key, b int, c int); create table t2(a int, b int, d int not null);
create table t3(a int not null unique, e int); create table t4(a int, b int, f int); create index on t4(a); create index on t2(b,a);
insert into t1 values (1,1,1),(2,2,null),(3,null,2),(4,1,3),(5,null,null);
insert into t2 values (1,1,1),(1,2,2),(2,null,3),(null,1,1),(null,null,2),(3,3,0);
insert into t3 values (1,1),(2,null),(3,2),(6,3);
insert into t4 values (1,null,1),(2,2,2),(2,2,2),(null,3,null),(4,1,0);
create table t6(a int, b int, g int generated always as (coalesce(a, 0) + b) stored, h int generated always as (b * 2) virtual);
insert into t6(a,b) values (1,2),(2,null),(null,3),(3,1),(1,2); analyze t6;
analyze t0; analyze t1; analyze t2; analyze t3; analyze t4''' + ''.join(f'; create view {v}({",".join(c)}) as {q}' for v, (c, q) in VIEWS.items())

KINDS = ['other rows', 'XX000', 'lost connections', 'other errors', 'missing errors', 'timeouts']


def main():
    args = [a for a in sys.argv[1:] if a != '--setup']
    if len(args) != 2:
        sys.exit(__doc__)
    # A query that PostgreSQL does not answer in a second is discarded.
    g = Server(int(args[0]), ["set statement_timeout='5s'", *SETTINGS])
    p = Server(int(args[1]), ["set statement_timeout='1s'"])
    if '--setup' in sys.argv:
        for s in g, p:
            for name in ('t0','t1','t2','t3','t4','t5','t6'): s.run(f'drop table if exists {name} cascade')
            r = s.run(SETUP)
            if r[0] != 'OK':
                sys.exit(f'setup on port {s.port}: {r[1]}')
    R.seed(int(os.environ.get('SEED', '1')))
    seconds, limit, keep = float(os.environ.get('T', '50')), int(os.environ.get('N', '0')), int(os.environ.get('K', '4'))
    only_dml = os.environ.get('DML') == '1'
    log = open(os.environ['LOG'], 'w') if os.environ.get('LOG') else None
    start, n, answered, counts, examples = time.time(), 0, 0, {}, {}
    while n < limit if limit else time.time() - start < seconds:
        q = dml() if on('dml') and (only_dml or R.random() < .15) else query()
        n += 1
        text = str(q)
        b = p.run(text)
        answered += b[0] == 'OK'
        v = verdict(g, p, text, b)
        if not v:
            continue
        if log:
            log.write(v[:60] + '\t' + text + '\n')
            log.flush()
        counts[v] = counts.get(v, 0) + 1
        shown = examples.setdefault(v, [])
        if len(shown) < keep:
            shown.append(text if kind(v) == 'timeouts' else str(shrink(g, p, q, v)))
    total = dict.fromkeys(KINDS, 0)
    for v, c in counts.items():
        total[kind(v)] += c
    print(f'{n} queries, {answered} answered by PostgreSQL (which ended {p.lost} connections): '
          + ', '.join(f'{c} {k}' for k, c in total.items()))
    for v, c in sorted(counts.items(), key=lambda x: -x[1]):
        print('##', v, c)
        for x in sorted(examples[v], key=len):
            print('   ', x)


if __name__ == '__main__':
    main()
