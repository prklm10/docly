import { Link, NavLink, Outlet } from "react-router-dom";

/**
 * Shared page shell: a small nav bar plus the routed page content.
 */
export default function Layout() {
  return (
    <div className="app-shell">
      <header className="app-header">
        <Link to="/" className="app-brand">
          Document Workbench
        </Link>
        <nav className="app-nav">
          <NavLink to="/" end className={({ isActive }) => (isActive ? "active" : "")}>
            Upload
          </NavLink>
          <NavLink to="/documents" className={({ isActive }) => (isActive ? "active" : "")}>
            Documents
          </NavLink>
          <NavLink to="/ask" className={({ isActive }) => (isActive ? "active" : "")}>
            Ask
          </NavLink>
        </nav>
      </header>
      <main>
        <Outlet />
      </main>
    </div>
  );
}
