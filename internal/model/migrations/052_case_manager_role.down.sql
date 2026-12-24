DELETE FROM policies WHERE v0 = 'role::Case Manager';
UPDATE policies SET v1 = 'role::User' WHERE ptype = 'g' AND v1 = 'role::Case Manager';
UPDATE users SET role = 'User' WHERE role = 'Case Manager';
