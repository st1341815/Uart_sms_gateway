import {BrowserRouter, Route, Routes} from 'react-router-dom';
import {QueryProvider} from './providers/QueryProvider';
import {ProtectedRoute} from './components/ProtectedRoute';
import Layout from './components/Layout';
import Login from './pages/Login';
import OIDCCallback from './pages/OIDCCallback';
import Dashboard from './pages/Dashboard';
import Messages from './pages/Messages';
import SerialControl from './pages/SerialControl';
import NotificationChannels from './pages/NotificationChannels';
import ScheduledTasksConfig from './pages/ScheduledTasksConfig';
import ChangePassword from './pages/ChangePassword';
import OpenAPIAccess from './pages/OpenAPIAccess';
import BackupRestore from './pages/BackupRestore';
import AndroidDevices from './pages/AndroidDevices';
import Logs from './pages/Logs';
import {Toaster} from "@/components/ui/sonner.tsx";

function App() {
    return (
        <QueryProvider>
            <BrowserRouter>
                <Routes>
                    {/* 公开路由 */}
                    <Route path="/login" element={<Login/>}/>
                    <Route path="/oidc/callback" element={<OIDCCallback/>}/>

                    {/* 受保护的路由 */}
                    <Route
                        path="/"
                        element={
                            <ProtectedRoute>
                                <Layout/>
                            </ProtectedRoute>
                        }
                    >
                        <Route index element={<Dashboard/>}/>
                        <Route path="messages" element={<Messages/>}/>
                        <Route path="serial" element={<SerialControl/>}/>
                        <Route path="notifications" element={<NotificationChannels/>}/>
                        <Route path="scheduled-tasks" element={<ScheduledTasksConfig/>}/>
                        <Route path="account" element={<ChangePassword/>}/>
                        <Route path="openapi" element={<OpenAPIAccess/>}/>
                        <Route path="android" element={<AndroidDevices/>}/>
                        <Route path="backup" element={<BackupRestore/>}/>
                        <Route path="logs" element={<Logs/>}/>
                    </Route>
                </Routes>
            </BrowserRouter>

            <Toaster/>
        </QueryProvider>
    );
}

export default App;
