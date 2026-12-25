#!/usr/bin/env python3
"""Translates the stemmers of Snowball in the sources of PostgreSQL to Go.

Usage: scripts/gen-snowball.py postgres/src/backend/snowball internal/tsearch/snowball
       gofmt -w internal/tsearch/snowball/*_gen.go   # new files only

The C code comes from the Snowball compiler and uses a small part of C: this is a
recursive descent parser for that part. The functions of utilities.c are in runtime.go.
The translation was compared with ts_lexize of PostgreSQL 18.3 on 628894 pairs of a
language and a word.
"""
import re, sys
TOK=re.compile(r"\s+|/\*.*?\*/|(0x[0-9a-fA-F]+|\d+|'(?:\\.|[^'])'|[A-Za-z_]\w*|->|\+\+|--|<<|>>|<=|>=|==|!=|&&|\|\||\+=|-=|[-+*/%<>=!&|^~?:;,(){}\[\].])",re.S)
def lex(s):
    o=[];i=0
    while i<len(s):
        m=TOK.match(s,i)
        if not m: raise Exception("lex "+s[i:i+40])
        if m.group(1): o.append(m.group(1))
        i=m.end()
    return o
PREC={'||':1,'&&':2,'|':3,'^':4,'&':5,'==':6,'!=':6,'<':7,'>':7,'<=':7,'>=':7,'<<':8,'>>':8,'+':9,'-':9,'*':10,'/':10,'%':10}
class P:
    def __init__(s,t): s.t=t;s.i=0;s.n=0;s.scopes=[{}];s.decl=[]
    def pk(s,k=0): return s.t[s.i+k] if s.i+k<len(s.t) else None
    def nx(s): s.i+=1; return s.t[s.i-1]
    def ex(s,x):
        t=s.nx()
        if t!=x: raise Exception(f"want {x} got {t} near {' '.join(s.t[s.i-8:s.i+8])}")
    # expressions -> (type,text)
    def expr(s,p=1):
        l=s.unary()
        while s.pk() in PREC and PREC[s.pk()]>=p:
            op=s.nx(); r=s.expr(PREC[op]+1)
            if op in('&&','||'): l=('b',f"({B(l)} {op} {B(r)})")
            elif PREC[op] in(6,7):
                if l[0]=='s': l=('b',f"({l[1]} {op} nil)")
                else: l=('b',f"({I(l)} {op} {I(r)})")
            else: l=('i',f"({I(l)} {op} {I(r)})")
        return l
    def unary(s):
        t=s.pk()
        if t=='!': s.nx(); x=s.unary(); return ('b','!'+B(x))
        if t=='-': s.nx(); x=s.unary(); return ('i','-'+I(x))
        if t=='&': s.nx(); x=s.unary(); return ('i','&'+x[1])
        return s.post()
    def var(s,n):
        for sc in reversed(s.scopes):
            if n in sc: return sc[n]
        return n
    def post(s):
        t=s.nx()
        if t=='(':
            x=s.expr(); s.ex(')'); return x
        if re.match(r"\d|'",t): return ('i',t)
        if s.pk()=='(':
            s.nx();a=[]
            while s.pk()!=')':
                a.append(s.expr())
                if s.pk()==',': s.nx()
            s.nx()
            ty='s' if t in('slice_to','assign_to') else 'i'
            if t in('slice_from_s','insert_s') and a[-1][1]=='0': a[-1]=('i','""')
            return (ty,f"{t}({', '.join(x[1] for x in a)})")
        if t=='z' and s.pk()=='->':
            s.nx();f=s.nx()
            if s.pk()=='[':
                s.nx();x=s.expr();s.ex(']')
                if f=='p': return ('i',f"int(z.p[{I(x)}])")
                return ('s' if f=='S' else 'i',f"z.{f}[{I(x)}]")
            return ('p' if f=='p' else 'i',"z."+f)
        return ('i',s.var(t))
    def simple(s,end):
        l=s.unary();op=s.nx()
        if op in('++','--'): r=l[1]+op
        elif op in('=','+=','-='):
            x=s.expr(); r=f"{l[1]} {op} {x[1] if l[0]=='s' else I(x)}"
        else: raise Exception("simple "+op)
        if end: s.ex(end)
        return r
    def stmt(s,out):
        t=s.pk()
        if t=='{': s.block(out);return False
        if t==';': s.nx();return False
        if t=='(' and s.pk(1)=='void': 
            while s.nx()!=';':pass
            return False
        if t=='int':
            s.nx();n=s.nx();s.n+=1;g=f"{n}{s.n}_";s.scopes[-1][n]=g;s.decl.append(g)
            if s.pk()=='=': s.nx();x=s.expr();out.append(f"{g} = {I(x)}")
            else: out.append(f"_ = {g}")
            s.ex(';');return False
        if t=='if':
            s.nx();s.ex('(');c=s.expr();s.ex(')');b=[];s.stmt1(b)
            out.append(f"if {B(c)} {{");out+=b
            if s.pk()=='else':
                s.nx();b=[];s.stmt1(b);out.append("} else {");out+=b
            out.append("}");return False
        if t=='while':
            s.nx();s.ex('(');c=s.expr();s.ex(')');b=[];s.stmt1(b)
            out.append("for {" if c[1]=='1' else f"for {B(c)} {{");out+=b;out.append("}");return False
        if t=='do':
            s.nx();b=[];s.stmt1(b);s.ex('while');s.ex('(');c=s.expr();s.ex(')');s.ex(';')
            out.append("for {");out+=b;out.append(f"if !{B(c)} {{ break }}");out.append("}");return False
        if t=='for':
            s.nx();s.ex('(')
            a='' if s.pk()==';' else s.simple(None);s.ex(';')
            c='' if s.pk()==';' else B(s.expr());s.ex(';')
            u='' if s.pk()==')' else s.simple(None);s.ex(')');b=[];s.stmt1(b)
            out.append(f"for {a}; {c}; {u} {{");out+=b;out.append("}");return False
        if t=='switch':
            s.nx();s.ex('(');c=s.expr();s.ex(')');s.ex('{');out.append(f"switch {I(c)} {{");last=True;first=True
            while s.pk()!='}':
                if s.pk() in('case','default'):
                    if not first and not last: out.append("fallthrough")
                    first=False
                    k=s.nx()
                    if k=='case': v=s.expr();out.append(f"case {v[1]}:")
                    else: out.append("default:")
                    s.ex(':');last=False
                else: last=s.stmt(out)
            s.nx();out.append("}");return False
        if t in('break','continue'): s.nx();s.ex(';');out.append(t);return True
        if t=='goto': s.nx();l=s.nx();s.ex(';');out.append("goto "+l);return True
        if t=='return': s.nx();x=s.expr();s.ex(';');out.append("return "+ (x[1] if x[0]!='b' else f"b2i({x[1]})"));return True
        if s.pk(1)==':': s.nx();s.nx();out.append(t+":");return False
        out.append(s.simple(';'));return False
    def stmt1(s,out):
        s.scopes.append({});s.stmt(out);s.scopes.pop()
    def block(s,out):
        s.ex('{');out.append('{');s.scopes.append({})
        while s.pk()!='}': s.stmt(out)
        s.nx();s.scopes.pop();out.append('}')
def B(x): return x[1] if x[0]=='b' else f"({x[1]} != 0)"
def I(x): return x[1] if x[0]!='b' else f"b2i({x[1]})"
def quote(symbols):
    o=''
    for t in re.findall(r"0x[0-9a-fA-F]+|\d+|'(?:\\.|[^'])'",symbols):
        c=ord(eval(t)) if t[0]=="'" else int(t,0)
        o+=chr(c) if 32<=c<127 and chr(c) not in '"\\\\' else "\\x%02x"%c
    return '"'+o+'"'
def conv(lang,src):
    src=re.sub(r"/\*.*?\*/","",src,flags=re.S);src=re.sub(r"#ifdef __cplusplus.*?#endif","",src,flags=re.S);src=re.sub(r"^#.*$","",src,flags=re.M)
    out=[f"// Code generated by scripts/gen-snowball.py from stem_UTF_8_{lang}.c; DO NOT EDIT.","","package snowball",""]
    pre=lang+"_"
    names=set()
    text={}
    for m in re.finditer(r"static const (?:symbol|unsigned char) (\w+)\[\d*\] = \{(.*?)\};",src,re.S):
        text[m[1]]=quote(m[2])
        if not re.fullmatch(r"s_\d+_\d+",m[1]): # these are in the tables only
            out.append(f"const {pre}{m[1]} = {text[m[1]]}");names.add(m[1])
    for m in re.finditer(r"static const struct among (\w+)\[\d+\] =\s*\{(.*?)\};",src,re.S):
        names.add(m[1]);out.append(f"\nvar {pre}{m[1]} = []among{{")
        for r in re.findall(r"\{(.*?)\}",m[2]):
            a=[x.strip() for x in r.split(',')]
            out.append("{%s, %s, %s, %s},"%('""' if a[1]=='0' else text[a[1]],a[2],a[3],'nil' if a[4]=='0' else a[4]))
        out.append("}")
    for m in re.finditer(r"^(?:static|extern) int (\w+)\(struct SN_env \* z\) (\{.*?^\})",src,re.S|re.M):
        names.add(m[1]);p=P(lex(m[2]));b=[];p.block(b);b=b[1:-1]
        lab=set(re.findall(r"goto (\w+)",'\n'.join(b)));b=[x for x in b if not(re.fullmatch(r"lab\d+:",x) and x[:-1] not in lab)]
        out.append(f"\nfunc {m[1]}(z *env) int {{")
        if p.decl: out.append("var "+", ".join(p.decl)+" int");out.append("_"+", _"*(len(p.decl)-1)+" = "+", ".join(p.decl))
        out+=[x+(" ;" if x.endswith(":") and x.startswith("lab") else "") for x in b];out.append("}")
    m=re.search(r"_create_env\(void\) \{ return SN_create_env\((\d+), (\d+)\)",src)
    t='\n'.join(out)
    t=re.sub(r"\b(r_\w+|s_\d\w*|a_\d+|g_\w+)\b",lambda k:pre+k[1] if k[1] in names else k[1],t)
    return t+"\n", f"\"{lang}\": {{{lang}_UTF_8_stem, {m[1]}, {m[2]}}},"
if __name__=='__main__':
    import glob,os
    table=[]
    for f in sorted(glob.glob(sys.argv[1]+"/libstemmer/stem_UTF_8_*.c")):
        l=os.path.basename(f)[11:-2]
        text,row=conv(l,open(f).read()); table.append(row)
        open(f"{sys.argv[2]}/{l}_gen.go",'w').write(text)
    with open(sys.argv[2]+"/stemmers_gen.go",'w') as o:
        o.write("// Code generated by scripts/gen-snowball.py; DO NOT EDIT.\n\npackage snowball\n\nvar stemmers = map[string]stemmer{\n"+'\n'.join(table)+"\n}\n")
