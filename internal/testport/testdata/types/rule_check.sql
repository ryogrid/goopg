-- The parse analysis of CREATE RULE.
create table t(a int); create table l(a int);
create rule r1 as on insert to t do also insert into l values (new.a);
create rule r2 as on delete to t do instead nothing;
create rule r3 as on insert to t do also select old.a;
create rule r4 as on insert to t where a > 1 do also select 1;
create rule r5 as on update to t where old.a > new.b do also select 1;
create rule r6 as on update to t do also update l set a = new.a where l.a = old.a returning a;
create rule r7 as on update to t do also (update l set a = new.a from new where l.a = old.a);
create rule r11 as on update to t where a > 1 do also select 1;
create rule r12 as on delete to t where a > 1 and exists (select 1 from l where l.a = old.a) do also select 1;
create rule r13 as on delete to t do instead (delete from l returning a; delete from l returning a);
create rule r8 as on update to t where new.a do also select 1;
create rule r9 as on update to t do also insert into l select new.*;
create rule r10 as on update to t do also insert into l select a from new;
