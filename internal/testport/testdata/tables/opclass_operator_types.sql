-- The operators of an operator class exist for the types that are written.
create type e1 as enum('a','b'); create type co as (x int);
create operator class e_bool for type e1 using btree as operator 1 <(e1,e1), function 1 enum_cmp(e1,e1);
create operator class e_any for type e1 using btree as operator 1 <(anyenum,anyenum), function 1 enum_cmp(anyenum,anyenum);
create function lt(co,co) returns boolean language sql immutable as 'select ($1).x < ($2).x'; create operator <! (leftarg=co,rightarg=co,function=lt);
create operator class c1 for type co using btree as operator 1 <!(co,co), function 1 btrecordcmp(record,record);
create operator class c2 for type co using btree as operator 1 <(co,co), function 1 btrecordcmp(record,record);
